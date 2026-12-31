// Package ratingclient reads the charges of a billing account from Rating's TMF678
// appliedCustomerBillingRate API.
package ratingclient

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/billing-invoicing/internal/adapter/tokenrefresh"
	"tmf/services/billing-invoicing/internal/core/domain"
	"tmf/services/billing-invoicing/internal/core/ports"
)

const (
	chargePath = "/tmf-api/customerBillManagement/v4/appliedCustomerBillingRate"
	pageSize   = 500
	// maxCharges bounds how many charges of one billing account a run reads: a run holds them in
	// memory, and a bound turns a runaway pagination into an error.
	maxCharges = 100_000
	// maxBody bounds one page of the response.
	maxBody = 16 << 20
)

// TokenSource supplies the access token the service presents to Rating as itself (OAuth2 client
// credentials, scope charge:read:any): Rating answers a bearer token only.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// Client implements ports.ChargeSource over Rating's HTTP API.
type Client struct {
	base   string
	http   *http.Client
	tokens TokenSource
}

var _ ports.ChargeSource = (*Client)(nil)

// New returns a client of the Rating service at base (a URL without a trailing path), with a
// timeout for each request, that presents the token tokens supplies. A token that cannot be had
// fails the read (ErrChargesUnavailable) before any request is sent, so nothing is billed.
func New(base string, timeout time.Duration, tokens TokenSource) *Client {
	return &Client{base: base, http: &http.Client{Timeout: timeout}, tokens: tokens}
}

type money struct {
	Value json.Number `json:"value"`
}

type charge struct {
	ID                string `json:"id"`
	Type              string `json:"type"`
	Date              string `json:"date"`
	IsBilled          bool   `json:"isBilled"`
	Description       string `json:"description"`
	TaxExcludedAmount struct {
		Unit  string      `json:"unit"`
		Value json.Number `json:"value"`
	} `json:"taxExcludedAmount"`
	TaxIncludedAmount money `json:"taxIncludedAmount"`
	AppliedTax        []struct {
		TaxRate   *json.Number `json:"taxRate"`
		TaxAmount money        `json:"taxAmount"`
	} `json:"appliedTax"`
	Characteristic []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"characteristic"`
}

func (c charge) toDomain() domain.RatedCharge {
	rc := domain.RatedCharge{
		ID: c.ID, Type: c.Type, Date: c.Date, IsBilled: c.IsBilled, Description: c.Description,
		Currency: c.TaxExcludedAmount.Unit, Net: c.TaxExcludedAmount.Value.String(), Gross: c.TaxIncludedAmount.Value.String(),
	}
	// A charge without an applied tax, or with a null or absent rate, has an unknown rate: the
	// rate stays empty and the charge is held, never read as 0%.
	if len(c.AppliedTax) > 0 {
		rc.Tax = c.AppliedTax[0].TaxAmount.Value.String()
		if c.AppliedTax[0].TaxRate != nil {
			rc.TaxRate = c.AppliedTax[0].TaxRate.String()
		}
	}
	for _, ch := range c.Characteristic {
		switch ch.Name {
		case "orderId":
			rc.OrderID = ch.Value
		case "itemId":
			rc.ItemID = ch.Value
		case "offeringId":
			rc.OfferingID = ch.Value
		case "quantity":
			rc.Quantity = ch.Value
		}
	}
	return rc
}

// Charges reads every charge of the billing account, page by page until the total Rating reports.
func (c *Client) Charges(ctx context.Context, billingAccountID string) ([]domain.RatedCharge, error) {
	var out []domain.RatedCharge
	for {
		page, total, err := c.page(ctx, billingAccountID, len(out))
		if err != nil {
			return nil, fmt.Errorf("%w: %w", domain.ErrChargesUnavailable, err)
		}
		out = append(out, page...)
		if len(page) == 0 || len(out) >= total {
			return out, nil
		}
		if len(out) >= maxCharges {
			return nil, fmt.Errorf("%w: more than %d charges", domain.ErrChargesUnavailable, maxCharges)
		}
	}
}

func (c *Client) page(ctx context.Context, billingAccountID string, offset int) ([]domain.RatedCharge, int, error) {
	q := url.Values{"billingAccount.id": {billingAccountID}, "offset": {strconv.Itoa(offset)}, "limit": {strconv.Itoa(pageSize)}}
	resp, err := tokenrefresh.Do(ctx, c.http, c.tokens, "rating", func(tok string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+chargePath+"?"+q.Encode(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		if id, ok := ctx.Value(rabbitmq.ContextKeyCorrelationID).(string); ok {
			req.Header.Set(rabbitmq.HeaderCorrelationID, id)
		}
		return req, nil
	})
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("rating answered %d", resp.StatusCode)
	}
	total, err := strconv.Atoi(resp.Header.Get("X-Total-Count"))
	if err != nil {
		return nil, 0, fmt.Errorf("rating's X-Total-Count is not a number: %w", err)
	}
	var list []charge
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(&list); err != nil {
		return nil, 0, fmt.Errorf("rating's response is not a list of charges: %w", err)
	}
	out := make([]domain.RatedCharge, len(list))
	for i, ch := range list {
		out[i] = ch.toDomain()
	}
	return out, total, nil
}
