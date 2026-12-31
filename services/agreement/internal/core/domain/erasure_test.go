package domain_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"tmf/services/agreement/internal/core/domain"
)

func TestErasureResult(t *testing.T) {
	assert.False(t, domain.ErasureResult{AuditRows: 5}.Found(), "redacted audit rows alone are not a finding")
	assert.True(t, domain.ErasureResult{Agreements: 1}.Found())
}

func TestIsTombstone(t *testing.T) {
	assert.True(t, domain.IsTombstone("erased-0b0b3b3e-5d5a-4a4a-8a8a-1c1c1c1c1c1c"))
	assert.False(t, domain.IsTombstone("0a1b2c3d-0000-4000-8000-abcdef012345"))
	assert.False(t, domain.IsTombstone(""))
}

// The anonymised agreement keeps the contract (order, items, terms, validity, signature) and loses the
// link to the person.
func TestAnonymised(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	a, err := domain.AgreementOf(domain.OrderCompletedEvent{
		SagaID: "saga-1", OrderID: "0a1b2c3d-0000-4000-8000-abcdef012345", CustomerID: "cust-1", Items: []byte(`[{"id":"i1","offeringId":"o1"}]`),
	}, at, time.Hour)
	assert.NoError(t, err)

	got := a.Anonymised("erased-x")

	assert.Equal(t, "erased-x", got.CustomerID)
	assert.Empty(t, got.SagaID)
	assert.Equal(t, domain.ErasedName, got.Name)
	assert.Equal(t, a.ID, got.ID)
	assert.Equal(t, a.OrderID, got.OrderID)
	assert.Equal(t, a.Items, got.Items)
	assert.Equal(t, a.Terms, got.Terms)
	assert.Equal(t, a.ValidUntil, got.ValidUntil)
	assert.Equal(t, "cust-1", a.CustomerID, "the original is not changed")
}

func TestCanonicalCustomerID(t *testing.T) {
	assert.Equal(t, "0a1b2c3d-0000-4000-8000-abcdef012345", domain.CanonicalCustomerID(" {0A1B2C3D-0000-4000-8000-ABCDEF012345} "))
	assert.Equal(t, "Customer-ABC", domain.CanonicalCustomerID(" Customer-ABC "), "an id that is not a uuid is only trimmed")
}
