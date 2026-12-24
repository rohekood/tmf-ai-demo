// Package ordersource reads completed orders from Order Management's TMF622 REST API.
package ordersource

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/product-inventory/internal/core/domain"
	"tmf/services/product-inventory/internal/core/ports"
)

// orderPath is the TMF622 ProductOrder collection of services/order-management.
const orderPath = "/tmf-api/productOrderingManagement/v4/productOrder/"

type httpSource struct {
	base   string
	client *http.Client
}

// New returns an OrderSource that reads from the Order Management at baseURL (no trailing slash
// needed).
func New(baseURL string) ports.OrderSource {
	return &httpSource{base: strings.TrimRight(baseURL, "/"), client: &http.Client{Timeout: 10 * time.Second}}
}

func (s *httpSource) GetOrder(ctx context.Context, id string) (domain.Order, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.base+orderPath+url.PathEscape(id), nil)
	if err != nil {
		return domain.Order{}, fmt.Errorf("build order request: %w", err)
	}
	if corr, _ := ctx.Value(rabbitmq.ContextKeyCorrelationID).(string); corr != "" {
		req.Header.Set(rabbitmq.HeaderCorrelationID, corr)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return domain.Order{}, fmt.Errorf("get order: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return domain.Order{}, domain.ErrOrderNotFound
	default:
		if permanentStatus(resp.StatusCode) {
			return domain.Order{}, fmt.Errorf("get order: order management answered %d: %w", resp.StatusCode, domain.ErrOrderRejected)
		}
		// 408, 429, 5xx and anything unexpected may pass: retried.
		return domain.Order{}, fmt.Errorf("get order: order management answered %d", resp.StatusCode)
	}
	var o struct {
		ID         string `json:"id"`
		ExternalID string `json:"externalId"`
		Party      []struct {
			ID   string `json:"id"`
			Role string `json:"role"`
		} `json:"relatedParty"`
		Items json.RawMessage `json:"productOrderItem"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&o); err != nil {
		return domain.Order{}, fmt.Errorf("decode order: %w", err)
	}
	order := domain.Order{ID: o.ID, SagaID: o.ExternalID, Items: o.Items}
	for _, p := range o.Party {
		if p.Role == "customer" {
			order.CustomerID = p.ID
			break
		}
	}
	return order, nil
}

// permanentStatus reports whether a non-200 answer can never change on a retry: a client error,
// except the ones that mean "try again" (408 Request Timeout, 429 Too Many Requests).
func permanentStatus(code int) bool {
	return code >= 400 && code < 500 && code != http.StatusRequestTimeout && code != http.StatusTooManyRequests
}
