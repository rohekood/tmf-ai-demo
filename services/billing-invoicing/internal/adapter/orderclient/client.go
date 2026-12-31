// Package orderclient reads one order from Order Management's TMF622 productOrder API: the source
// of the order -> checkout saga link of the orders completed before Billing recorded it from
// evt.order.management.completed.
package orderclient

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/billing-invoicing/internal/core/domain"
	"tmf/services/billing-invoicing/internal/core/ports"
)

const (
	orderPath = "/tmf-api/productOrderingManagement/v4/productOrder/"
	// stateCompleted is Order Management's terminal state of an order whose checkout saga completed.
	stateCompleted = "completed"
	// maxBody bounds the response.
	maxBody = 4 << 20
)

// TokenSource supplies the access token the service presents to Order Management as itself (OAuth2
// client credentials, scope order:read:any): the API answers a bearer token only.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// Client implements ports.OrderSource over Order Management's HTTP API.
type Client struct {
	base   string
	http   *http.Client
	tokens TokenSource
}

var _ ports.OrderSource = (*Client)(nil)

// New returns a client of the Order Management service at base (a URL without a trailing path),
// with a timeout for each request, that presents the token tokens supplies.
func New(base string, timeout time.Duration, tokens TokenSource) *Client {
	return &Client{base: base, http: &http.Client{Timeout: timeout}, tokens: tokens}
}

type orderJSON struct {
	ID         string `json:"id"`
	ExternalID string `json:"externalId"`
	State      string `json:"state"`
	Party      []struct {
		ID   string `json:"id"`
		Role string `json:"role"`
	} `json:"relatedParty"`
}

// CompletedOrder reads the order. An unknown order, or one that is not completed, answers false: only
// a completed order has the link Billing records (its externalId is the checkout saga that paid for it).
func (c *Client) CompletedOrder(ctx context.Context, orderID string) (domain.OrderCompletedEvent, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+orderPath+url.PathEscape(orderID), nil)
	if err != nil {
		return domain.OrderCompletedEvent{}, false, err
	}
	tok, err := c.tokens.Token(ctx)
	if err != nil {
		return domain.OrderCompletedEvent{}, false, fmt.Errorf("no token for order management: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if id, ok := ctx.Value(rabbitmq.ContextKeyCorrelationID).(string); ok {
		req.Header.Set(rabbitmq.HeaderCorrelationID, id)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return domain.OrderCompletedEvent{}, false, err
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return domain.OrderCompletedEvent{}, false, nil
	default:
		return domain.OrderCompletedEvent{}, false, fmt.Errorf("order management answered %d", resp.StatusCode)
	}
	var o orderJSON
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(&o); err != nil {
		return domain.OrderCompletedEvent{}, false, fmt.Errorf("order management's response is not an order: %w", err)
	}
	if o.State != stateCompleted {
		return domain.OrderCompletedEvent{}, false, nil
	}
	evt := domain.OrderCompletedEvent{SagaID: o.ExternalID, OrderID: orderID}
	for _, p := range o.Party {
		if p.Role == "customer" {
			evt.CustomerID = p.ID
			break
		}
	}
	return evt, true, nil
}
