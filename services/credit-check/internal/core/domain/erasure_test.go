package domain_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"tmf/services/credit-check/internal/core/domain"
)

func TestErasureResult(t *testing.T) {
	assert.False(t, domain.ErasureResult{AuditRows: 5}.Found(), "redacted audit rows alone are not a finding")
	assert.True(t, domain.ErasureResult{HistoryDeleted: 1}.Found())
	assert.True(t, domain.ErasureResult{HistoryRetained: 1}.Found())
	assert.True(t, domain.ErasureResult{Exemptions: 1}.Found())
	assert.True(t, domain.ErasureResult{HistoryRetained: 1}.Retained())
	assert.False(t, domain.ErasureResult{HistoryDeleted: 1, Exemptions: 2}.Retained())
}
