// Package orders is the southbound adapter to Order Management's TMF622 productOrder API: it reads
// the stored order (its customer, items and prices) that an operator's request to rate an order by
// hand names, so the request never supplies them.
//
// Contract: GET {baseURL}/tmf-api/productOrderingManagement/v4/productOrder/{id} with a bearer
// token of the scope "order:read:any" (docs/interfaces/order-management.json): 200 with the order
// (state, relatedParty [{id, role customer}], productOrderItem as the cart carried the items),
// 404 for an unknown order. The items are the ones evt.order.management.completed carries.
package orders

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"tmf/services/rating/internal/core/domain"
	"tmf/services/rating/internal/core/ports"
)

// Path is the productOrder collection on Order Management.
const Path = "/tmf-api/productOrderingManagement/v4/productOrder"

// stateCompleted is the state of an order whose checkout saga completed.
const stateCompleted = "completed"

// maxAnswer bounds the answer read from Order Management.
const maxAnswer = 4 << 20

// TokenSource gives the bearer token of the calling service (apiauth.ClientCredentials).
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// Client implements ports.OrderSource over HTTP.
type Client struct {
	endpoint string
	tokens   TokenSource
	http     *http.Client
}

var _ ports.OrderSource = (*Client)(nil)

// New returns a client of Order Management at baseURL (an absolute http or https URL).
func New(baseURL string, tokens TokenSource, client *http.Client) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("the Order Management URL must be an absolute http or https URL")
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &Client{endpoint: strings.TrimRight(baseURL, "/") + Path + "/", tokens: tokens, http: client}, nil
}

type orderJSON struct {
	ID    string `json:"id"`
	State string `json:"state"`
	Party []struct {
		ID   string `json:"id"`
		Role string `json:"role"`
	} `json:"relatedParty"`
	Items json.RawMessage `json:"productOrderItem"`
}

// CompletedOrder returns the stored order as the event the consumer rates: domain.ErrNotFound for
// an unknown order, domain.ErrOrderNotCompleted when its state is not completed, an error wrapping
// domain.ErrOrdersUnavailable when Order Management cannot say, an error wrapping
// domain.ErrInvalidRating (a 400) when the order has several customer parties: it is refused, not
// rated for an arbitrary one.
func (c *Client) CompletedOrder(ctx context.Context, orderID string) (domain.OrderEvent, error) {
	unavailable := func(format string, args ...any) (domain.OrderEvent, error) {
		return domain.OrderEvent{}, fmt.Errorf("%w: %s", domain.ErrOrdersUnavailable, fmt.Sprintf(format, args...))
	}
	token, err := c.tokens.Token(ctx)
	if err != nil {
		return unavailable("no service token: %v", err)
	}
	// The endpoint was validated in New and the id is path-escaped: the request cannot fail to build.
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint+url.PathEscape(orderID), nil)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.http.Do(req)
	if err != nil {
		return unavailable("the request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return domain.OrderEvent{}, domain.ErrNotFound
	default:
		return unavailable("status %d", resp.StatusCode)
	}
	var o orderJSON
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(&o); err != nil {
		return unavailable("the answer is not a product order: %v", err)
	}
	if o.ID != orderID {
		return unavailable("the answer is the order %q, not the one asked for", o.ID)
	}
	if o.State != stateCompleted {
		return domain.OrderEvent{}, domain.ErrOrderNotCompleted
	}
	e := domain.OrderEvent{OrderID: o.ID, Items: o.Items}
	for _, p := range o.Party {
		if p.Role != "customer" {
			continue
		}
		if e.CustomerID != "" {
			return domain.OrderEvent{}, fmt.Errorf("%w: the order has several customers", domain.ErrInvalidRating)
		}
		e.CustomerID = p.ID
	}
	return e, nil
}
