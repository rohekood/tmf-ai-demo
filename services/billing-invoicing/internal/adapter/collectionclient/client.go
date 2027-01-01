// Package collectionclient charges an issued bill through Account Payment's billCollection
// operation, as the service itself (OAuth2 client credentials, scope payment:collect:any).
// Account Payment resolves the payment method on file and asks the gateway; this client never sees
// the method.
package collectionclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/billing-invoicing/internal/adapter/tokenrefresh"
	"tmf/services/billing-invoicing/internal/core/domain"
	"tmf/services/billing-invoicing/internal/core/ports"
)

// Path is Account Payment's operation that charges a bill with the payment method on file.
const Path = "/tmf-api/paymentManagement/v4/billCollection"

// maxBody bounds the response.
const maxBody = 1 << 20

// TokenSource supplies the access token the service presents to Account Payment as itself (OAuth2
// client credentials, scope payment:collect:any).
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// Client implements ports.PaymentCollector over Account Payment's HTTP API.
type Client struct {
	base   string
	http   *http.Client
	tokens TokenSource
}

var _ ports.PaymentCollector = (*Client)(nil)

// New returns a client of the Account Payment service at base (a URL without a trailing path), with
// a timeout for each request, that presents the token tokens supplies.
func New(base string, timeout time.Duration, tokens TokenSource) *Client {
	return &Client{base: base, http: &http.Client{Timeout: timeout}, tokens: tokens}
}

type payment struct {
	ID           string `json:"id"`
	Status       string `json:"status"`
	StatusReason string `json:"statusReason"`
}

type failure struct {
	Code string `json:"code"`
}

// refusals are the codes of Account Payment's answers that are definite: asking again cannot
// succeed until something outside changes, so the collection is recorded as failed with that code.
// Anything else that is not a payment (a 5xx, a timeout, a 401 or 403 from a credential that is
// being rotated, a body that does not decode) may pass and is retried.
var refusals = map[string]string{
	"noPaymentMethod":      domain.CollectNoPaymentMethod,
	"unknownAccount":       domain.CollectNoBillingAccount,
	"accountNotActive":     domain.CollectAccountNotActive,
	"idempotencyKeyReused": domain.CollectRejected,
	"badRequest":           domain.CollectRejected,
}

// notCharged are the codes of the answers that say no charge was made because the customer has no
// consent to recurring charges that covers the bill. They are not failures: the collection is
// skipped (CollectionResult.NotCharged), never retried.
var notCharged = map[string]string{
	"noConsent":        domain.CollectNoConsent,
	"consentWithdrawn": domain.CollectConsentWithdrawn,
	"consentAfterBill": domain.CollectConsentAfterBill,
}

// Collect asks Account Payment to charge the bill (see ports.PaymentCollector). The request is the
// bill id, its issue time, the customer and the amount: Account Payment derives its idempotency key from the bill
// id, so this call is safe to repeat.
func (c *Client) Collect(ctx context.Context, ch domain.CollectionCharge) (domain.CollectionResult, error) {
	res, err := c.collect(ctx, ch)
	if err != nil {
		return domain.CollectionResult{}, fmt.Errorf("%w: %w", domain.ErrCollectionUnavailable, err)
	}
	return res, nil
}

func (c *Client) collect(ctx context.Context, ch domain.CollectionCharge) (domain.CollectionResult, error) {
	// Marshalling strings and a number cannot fail.
	body, _ := json.Marshal(map[string]any{
		"customerId": ch.CustomerID,
		"bill":       map[string]string{"id": ch.BillID},
		// The consent must predate the bill: Account Payment decides with this time.
		"billIssuedAt": ch.BillIssuedAt.UTC().Format(time.RFC3339Nano),
		"amount":       map[string]any{"unit": ch.Currency, "value": json.Number(domain.FormatMinor(ch.Amount))},
	})
	resp, err := tokenrefresh.Do(ctx, c.http, c.tokens, "account payment", func(tok string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+Path, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		if id, ok := ctx.Value(rabbitmq.ContextKeyCorrelationID).(string); ok {
			req.Header.Set(rabbitmq.HeaderCorrelationID, id)
		}
		return req, nil
	})
	if err != nil {
		return domain.CollectionResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return domain.CollectionResult{}, err
	}
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
		return paymentResult(raw)
	}
	var f failure
	if json.Unmarshal(raw, &f) == nil {
		if reason, ok := refusals[f.Code]; ok {
			return domain.CollectionResult{Reason: reason}, nil
		}
		if reason, ok := notCharged[f.Code]; ok {
			return domain.CollectionResult{NotCharged: true, Reason: reason}, nil
		}
	}
	return domain.CollectionResult{}, fmt.Errorf("account payment answered %d", resp.StatusCode)
}

// paymentResult reads the payment Account Payment answers: captured (done, or since refunded or
// voided: the money was taken, and the allocation step knows what became of it) or declined.
func paymentResult(raw []byte) (domain.CollectionResult, error) {
	var p payment
	if err := json.Unmarshal(raw, &p); err != nil || p.ID == "" {
		return domain.CollectionResult{}, fmt.Errorf("account payment's answer is not a payment: %v", err)
	}
	switch p.Status {
	case "done", "refunded", "voided":
		return domain.CollectionResult{Paid: true, PaymentID: p.ID}, nil
	case "declined":
		reason := p.StatusReason
		if reason == "" {
			reason = domain.CollectDeclined
		}
		return domain.CollectionResult{Reason: reason}, nil
	}
	return domain.CollectionResult{}, fmt.Errorf("account payment's payment has the unknown status %q", p.Status)
}
