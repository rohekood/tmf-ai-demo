package domain_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"tmf/services/customer-engagement/internal/core/domain"
)

func TestErasureResult_FoundIsDataDeletedNotAuditRows(t *testing.T) {
	assert.False(t, domain.ErasureResult{}.Found())
	assert.False(t, domain.ErasureResult{AuditRows: 9}.Found())
	for _, r := range []domain.ErasureResult{{Messages: 1}, {Accounts: 1}, {Accruals: 1}, {Transactions: 1}} {
		assert.True(t, r.Found(), "%+v", r)
	}
}
