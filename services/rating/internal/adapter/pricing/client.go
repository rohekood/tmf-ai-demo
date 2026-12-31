// Package pricing is the southbound adapter to the Pricing service: it asks what a quantity of
// usage costs. Pricing owns prices, discounts and VAT, so Rating only forwards the question and
// stores the answer (docs/ARCHITECTURE.md s.7).
//
// Contract (Rating's side of the Pricing extension, gap-025-rating-usage): POST
// {baseURL}/tmf-api/pricing/v1/usagePrice with a bearer token of the scope "usage:price" and a
// JSON body {customerId, offeringId, usageType, quantity, usageDate}; 200 with {currency,
// netAmount, taxAmount, taxRate} for the whole quantity, 404 when the offering has no price for
// the usage type, anything else is a failure to be retried.
package pricing

import (
	"bytes"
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

// Path is the usage price endpoint on Pricing.
const Path = "/tmf-api/pricing/v1/usagePrice"

// maxAnswer bounds the answer read from Pricing.
const maxAnswer = 64 << 10

// TokenSource gives the bearer token of the calling service (apiauth.ClientCredentials).
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// Client implements ports.UsagePricer over HTTP.
type Client struct {
	endpoint string
	tokens   TokenSource
	http     *http.Client
}

var _ ports.UsagePricer = (*Client)(nil)

// New returns a client of the Pricing service at baseURL (an absolute http or https URL).
func New(baseURL string, tokens TokenSource, client *http.Client) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("the Pricing URL must be an absolute http or https URL")
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &Client{endpoint: strings.TrimRight(baseURL, "/") + Path, tokens: tokens, http: client}, nil
}

type request struct {
	CustomerID string `json:"customerId"`
	OfferingID string `json:"offeringId"`
	UsageType  string `json:"usageType"`
	Quantity   int64  `json:"quantity"`
	UsageDate  string `json:"usageDate"`
}

// PriceUsage asks Pricing for the price of the quantity. Every failure but "no such price" wraps
// domain.ErrPriceUnavailable.
func (c *Client) PriceUsage(ctx context.Context, q domain.UsagePriceQuery) (domain.UsagePriceAnswer, error) {
	var a domain.UsagePriceAnswer
	unavailable := func(format string, args ...any) (domain.UsagePriceAnswer, error) {
		return a, fmt.Errorf("%w: %s", domain.ErrPriceUnavailable, fmt.Sprintf(format, args...))
	}
	token, err := c.tokens.Token(ctx)
	if err != nil {
		return unavailable("no service token: %v", err)
	}
	// The request body is plain strings and numbers: it always marshals.
	body, _ := json.Marshal(request{
		CustomerID: q.CustomerID, OfferingID: q.OfferingID, UsageType: q.UsageType, Quantity: q.Quantity,
		UsageDate: q.Date.UTC().Format(time.RFC3339),
	})
	// The endpoint was validated in New: the request cannot fail to build.
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.http.Do(req)
	if err != nil {
		return unavailable("the request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return unavailable("the answer could not be read: %v", err)
	}
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return a, domain.ErrNoUsagePrice
	default:
		return unavailable("status %d", resp.StatusCode)
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return unavailable("the answer is not JSON of the contract")
	}
	return a, nil
}
