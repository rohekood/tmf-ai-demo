// Package paymentclient reads the payments of a customer's billing account from Account Payment's
// TMF666 billingAccount and TMF676 payment APIs.
package paymentclient

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/billing-invoicing/internal/core/domain"
	"tmf/services/billing-invoicing/internal/core/ports"
)

const (
	accountPath = "/tmf-api/accountManagement/v4/billingAccount"
	paymentPath = "/tmf-api/paymentManagement/v4/payment"
	pageSize    = 500
	// maxAccounts is the page of accounts read for a customer (Account Payment's maximum page).
	maxAccounts = 500
	// maxPayments bounds how many payments of one account a run reads: a run holds them in memory,
	// and a bound turns a runaway pagination into an error.
	maxPayments = 100_000
	// maxBody bounds one page of the response.
	maxBody = 16 << 20
)

// Client implements ports.PaymentSource over Account Payment's HTTP API. The API has no
// authentication yet (gap-025-account-payment-api-auth): it is cluster-internal, and this client
// sends no credential until that task defines one.
type Client struct {
	base string
	http *http.Client
}

var _ ports.PaymentSource = (*Client)(nil)

// New returns a client of the Account Payment service at base (a URL without a trailing path), with
// a timeout for each request.
func New(base string, timeout time.Duration) *Client {
	return &Client{base: base, http: &http.Client{Timeout: timeout}}
}

type paymentJSON struct {
	ID           string `json:"id"`
	CorrelatorID string `json:"correlatorId"`
	Status       string `json:"status"`
	Amount       struct {
		Unit  string      `json:"unit"`
		Value json.Number `json:"value"`
	} `json:"amount"`
	PaymentItem []struct {
		Item struct {
			ID string `json:"id"`
		} `json:"item"`
	} `json:"paymentItem"`
}

// amountPattern is a plain decimal of at most two fraction digits, as Account Payment renders one:
// no sign, no exponent. Money is never read through a float.
var amountPattern = regexp.MustCompile(`^(\d{1,9})(?:\.(\d{1,2}))?$`)

func (p paymentJSON) toDomain() (domain.Payment, error) {
	m := amountPattern.FindStringSubmatch(p.Amount.Value.String())
	if m == nil {
		return domain.Payment{}, fmt.Errorf("payment %s has an amount that is not a decimal of at most two fraction digits: %q", p.ID, p.Amount.Value.String())
	}
	cents, _ := strconv.ParseInt(m[1]+(m[2] + "00")[:2], 10, 64)
	out := domain.Payment{ID: p.ID, CorrelatorID: p.CorrelatorID, Status: p.Status, Currency: p.Amount.Unit, Amount: cents}
	if len(p.PaymentItem) > 0 {
		out.BillID = p.PaymentItem[0].Item.ID
	}
	return out, nil
}

// Payments finds the billing accounts of the customer (Account Payment's TMF666 accounts, which
// have their own uuid and name the customer as their related party), then reads every payment of
// each of them. Account Payment keeps one account per customer today (customer_id is unique), but
// the lookup is by related party and answers a list: every account it lists is read, so a second
// account would never have its payments ignored (charges held, later payments never allocated). A
// customer without an account has no payments.
func (c *Client) Payments(ctx context.Context, customerID string) ([]domain.Payment, error) {
	out, err := c.payments(ctx, customerID)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", domain.ErrPaymentsUnavailable, err)
	}
	return out, nil
}

func (c *Client) payments(ctx context.Context, customerID string) ([]domain.Payment, error) {
	var accounts []struct {
		ID string `json:"id"`
	}
	if err := c.get(ctx, accountPath, url.Values{"relatedParty.id": {customerID}, "limit": {strconv.Itoa(maxAccounts)}}, &accounts); err != nil {
		return nil, err
	}
	var out []domain.Payment
	for _, a := range accounts {
		for read := 0; ; {
			var page []paymentJSON
			q := url.Values{"account.id": {a.ID}, "offset": {strconv.Itoa(read)}, "limit": {strconv.Itoa(pageSize)}}
			if err := c.get(ctx, paymentPath, q, &page); err != nil {
				return nil, err
			}
			for _, p := range page {
				d, err := p.toDomain()
				if err != nil {
					return nil, err
				}
				out = append(out, d)
			}
			read += len(page)
			if len(page) < pageSize {
				break
			}
			if len(out) >= maxPayments {
				return nil, fmt.Errorf("more than %d payments", maxPayments)
			}
		}
	}
	return out, nil
}

// get reads a JSON list from path into v.
func (c *Client) get(ctx context.Context, path string, q url.Values, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path+"?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	if id, ok := ctx.Value(rabbitmq.ContextKeyCorrelationID).(string); ok {
		req.Header.Set(rabbitmq.HeaderCorrelationID, id)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("account payment answered %d on %s", resp.StatusCode, path)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(v); err != nil {
		return fmt.Errorf("account payment's response on %s is not a list: %w", path, err)
	}
	return nil
}
