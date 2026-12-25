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
	for _, cmd := range []string{AuthorizeCommand, VoidCommand} {
		d, ok := doc[cmd]
		assert.True(t, ok, "account-payment.json documents the consumed %s", cmd)
		assert.Contains(t, d.Description, "q.account.payment.saga")
	}
	assert.Contains(t, doc[VoidCommand].Description, "SagaVoided", "the void-before-authorize decision is documented")
	assert.Contains(t, doc[AuthorizeCommand].Description, "SAGA_PAYMENT_CONSUMER")
	assert.Contains(t, doc["GET "+AccountPath].Description, CustomerFilter)
	assert.Contains(t, doc["GET "+PaymentPath].Description, AccountFilter)
}
