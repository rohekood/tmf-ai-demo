package domain_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"tmf/pkg/erasure"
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

// RunOutcome is the outcome of one run's rows: retained when a history row is kept, erased when
// something was deleted, otherwise nothing_found (redacted audit rows alone are no finding).
func TestErasureResult_RunOutcome(t *testing.T) {
	assert.Equal(t, erasure.OutcomeRetained, domain.ErasureResult{HistoryRetained: 1, Exemptions: 1}.RunOutcome())
	assert.Equal(t, erasure.OutcomeErased, domain.ErasureResult{HistoryDeleted: 1}.RunOutcome())
	assert.Equal(t, erasure.OutcomeErased, domain.ErasureResult{Exemptions: 2}.RunOutcome())
	assert.Equal(t, erasure.OutcomeNothingFound, domain.ErasureResult{AuditRows: 4}.RunOutcome())
}
