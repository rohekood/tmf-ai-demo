package handler

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestContractDocumentsTheRoutes pins docs/interfaces/account-payment.json to the routes the
// handler serves and to the protocol names clients depend on.
func TestContractDocumentsTheRoutes(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "docs", "interfaces", "account-payment.json"))
	require.NoError(t, err)
	var doc map[string]struct {
		Description string `json:"description"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))

	for _, route := range []string{
		"POST " + AccountPath, "GET " + AccountPath, "GET " + AccountPath + "/{id}",
		"POST " + PaymentPath, "GET " + PaymentPath, "GET " + PaymentPath + "/{id}",
		"POST " + PaymentPath + "/{id}/refund", "POST " + BillCollectionPath,
		"POST " + ConsentPath, "GET " + ConsentPath, "GET " + ConsentPath + "/{id}", "POST " + ConsentPath + "/{id}/withdraw",
	} {
		_, ok := doc[route]
		assert.True(t, ok, "account-payment.json documents %s", route)
	}
	event, ok := doc[CustomerCreatedEvent]
	assert.True(t, ok, "account-payment.json documents the consumed %s", CustomerCreatedEvent)
	assert.Contains(t, event.Description, "q.account.payment.dlq", "the dead-letter queue is documented")
	assert.Contains(t, event.Description, "idempotent per customer id")
	capture := doc["POST "+PaymentPath].Description
	assert.Contains(t, capture, IdempotencyKeyHeader)
	assert.Contains(t, capture, ReplayedHeader)
	assert.Contains(t, capture, "503 unavailable", "the deadline/cancel response is documented")
	assert.Contains(t, capture, "retry with the same Idempotency-Key")
	assert.Contains(t, capture, "lower-case unit such as eur is 400", "the currency decision is documented")
	assert.Contains(t, capture, "paymentItem", "the bill a payment pays is documented")
	assert.Contains(t, capture, billReferredType)
	for _, cmd := range []string{AuthorizeCommand, VoidCommand, OrderCancelledEvent} {
		d, ok := doc[cmd]
		assert.True(t, ok, "account-payment.json documents the consumed %s", cmd)
		assert.Contains(t, d.Description, "q.account.payment.saga")
	}
	assert.Contains(t, doc[VoidCommand].Description, "SagaVoided", "the void-before-authorize decision is documented")
	assert.Contains(t, doc[AuthorizeCommand].Description, "SAGA_PAYMENT_CONSUMER")
	cancelled := doc[OrderCancelledEvent].Description
	for _, decision := range []string{"refund-<payment id>", "evt.payment.refunded", "already_refunded", "already_voided", "SagaVoided", "GATEWAY_TIMEOUT", "dead-lettered"} {
		assert.Contains(t, cancelled, decision, "the order cancel's decisions are documented")
	}
	refund := doc["POST "+PaymentPath+"/{id}/refund"].Description
	for _, decision := range []string{ScopeRefundAny, "401", "403", "insufficient_scope", "audit user", "refund-<payment id>", "notBillPayment", "notRefundable",
		"refundDeclined", "transactional outbox", "outbox_events", "evt.payment.refunded", "billingAccountId", "customerId", "Idempotent-Replayed"} {
		assert.Contains(t, refund, decision, "the operator refund's decisions are documented")
	}
	collect := doc["POST "+BillCollectionPath].Description
	for _, decision := range []string{ScopeCollectAny, "401", "403", "insufficient_scope", "bill-<billId>", "Idempotent-Replayed", "idempotencyKeyReused",
		"noPaymentMethod", "unknownAccount", "accountNotActive", "off session", "paymentItem", "AuthenticationRequired",
		"billIssuedAt", "noConsent", "consentWithdrawn", "consentAfterBill", "skipped"} {
		assert.Contains(t, collect, decision, "the bill collection's decisions are documented")
	}
	assert.Contains(t, collect, "clock-skew margin", "the skew rule between Billing's and this service's clock is documented")
	record := doc["POST "+ConsentPath].Description
	for _, decision := range []string{"unknownPaymentMethod", "consentChanged", "erased:<anything>"} {
		assert.Contains(t, record, decision, "the consent record's refusals are documented")
	}
	for _, route := range []string{"POST " + ConsentPath, "GET " + ConsentPath, "GET " + ConsentPath + "/{id}", "POST " + ConsentPath + "/{id}/withdraw"} {
		for _, decision := range []string{ScopeConsentRead, ScopeConsentReadAny, ScopeConsentWrite, ScopeConsentWriteAny, "401", "403", "insufficient_scope", "audit user"} {
			assert.Contains(t, doc[route].Description, decision, route+" documents its scopes")
		}
	}
	assert.Contains(t, doc["POST "+ConsentPath].Description, "never a client's", "the consent's time is the service's")
	assert.Contains(t, doc["POST "+ConsentPath+"/{id}/withdraw"].Description, "Idempotent-Replayed")
	assert.Contains(t, doc["GET "+AccountPath].Description, CustomerFilter)
	assert.Contains(t, doc["GET "+PaymentPath].Description, AccountFilter)
}

// TestBillingContractDocumentsTheRefundEvent pins docs/interfaces/billing.json to the event the
// handler publishes when a cancelled order's payment is refunded.
func TestBillingContractDocumentsTheRefundEvent(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "docs", "interfaces", "billing.json"))
	require.NoError(t, err)
	var doc map[string]struct {
		Description string         `json:"description"`
		Payload     map[string]any `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))
	refunded, ok := doc["evt.payment.refunded"]
	require.True(t, ok, "billing.json documents evt.payment.refunded")
	for _, field := range []string{"sagaId", "orderId", "paymentId", "billingAccountId", "customerId", "billId", "result", "amount", "reference"} {
		assert.Contains(t, refunded.Payload, field)
	}
	assert.Contains(t, refunded.Description, "duplicate")
}
