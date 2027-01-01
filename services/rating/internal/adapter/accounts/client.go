// Package accounts is the southbound adapter to Account Payment's TMF666 billingAccount API: it
// finds the billing account of a customer, so a charge can name the account by its own id (a
// TMF678 BillingAccountRef refers to a TMF666 BillingAccount by that id).
//
// Contract: GET {baseURL}/tmf-api/accountManagement/v4/billingAccount?relatedParty.id=<customer>
// answers a JSON list of accounts (each with its uuid id). Account Payment keeps one account per
// customer. The API asks for no credential yet (gap-025-account-payment-api-auth): it is
// cluster-internal, and this client sends none until that task defines one.
package accounts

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

// Path is the billing account collection on Account Payment.
const Path = "/tmf-api/accountManagement/v4/billingAccount"

// maxAnswer bounds the answer read from Account Payment.
const maxAnswer = 64 << 10

// Client implements ports.AccountResolver over HTTP.
type Client struct {
	endpoint string
	http     *http.Client
}

var _ ports.AccountResolver = (*Client)(nil)

// New returns a client of Account Payment at baseURL (an absolute http or https URL).
func New(baseURL string, client *http.Client) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("the Account Payment URL must be an absolute http or https URL")
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &Client{endpoint: strings.TrimRight(baseURL, "/") + Path, http: client}, nil
}

// AccountOf returns the id of the customer's billing account: domain.ErrNoAccount when it has
// none, an error wrapping domain.ErrAccountUnavailable when Account Payment cannot say.
func (c *Client) AccountOf(ctx context.Context, customerID string) (string, error) {
	unavailable := func(format string, args ...any) (string, error) {
		return "", fmt.Errorf("%w: %s", domain.ErrAccountUnavailable, fmt.Sprintf(format, args...))
	}
	q := url.Values{"relatedParty.id": {customerID}, "limit": {"1"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint+"?"+q.Encode(), nil)
	if err != nil {
		return unavailable("bad request: %v", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return unavailable("request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return unavailable("Account Payment answered %d", resp.StatusCode)
	}
	var list []struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(&list); err != nil {
		return unavailable("the answer is not a list of accounts: %v", err)
	}
	if len(list) == 0 {
		return "", domain.ErrNoAccount
	}
	if list[0].ID == "" {
		return unavailable("the account has no id")
	}
	return list[0].ID, nil
}
