package offering

import (
	"github.com/stretchr/testify/assert"
	"strings"
	"testing"
	"tmf/services/product-catalog-management/internal/core/domain"
)

func TestValidateLifecycleTransition(t *testing.T) {
	// Draft -> Active
	assert.NoError(t, validateLifecycleTransition(domain.LifecycleStatusDraft, domain.LifecycleStatusActive))
	assert.NoError(t, validateLifecycleTransition(domain.LifecycleStatusDraft, domain.LifecycleStatusRetired))

	// Active -> Suspended
	assert.NoError(t, validateLifecycleTransition(domain.LifecycleStatusActive, domain.LifecycleStatusSuspended))
	assert.NoError(t, validateLifecycleTransition(domain.LifecycleStatusActive, domain.LifecycleStatusRetired))

	// Suspended -> Active
	assert.NoError(t, validateLifecycleTransition(domain.LifecycleStatusSuspended, domain.LifecycleStatusActive))
	assert.NoError(t, validateLifecycleTransition(domain.LifecycleStatusSuspended, domain.LifecycleStatusRetired))

	// Retired -> Anything
	assert.Error(t, validateLifecycleTransition(domain.LifecycleStatusActive, domain.LifecycleStatusDraft))
	assert.Error(t, validateLifecycleTransition(domain.LifecycleStatusSuspended, domain.LifecycleStatusDraft))

	// Migration case
	assert.NoError(t, validateLifecycleTransition("", domain.LifecycleStatusActive))
	assert.Error(t, validateLifecycleTransition("UnknownStatus", domain.LifecycleStatusActive)) // Will fall through and return ErrInvalidInput
}

func TestValidateLifecycleTransition_DetailQuotesAndBoundsStatuses(t *testing.T) {
	err := validateLifecycleTransition(domain.LifecycleStatusActive, domain.LifecycleStatusDraft)
	assert.EqualError(t, err, `invalid input: lifecycleStatus cannot change from "Active" to "Draft"`)

	long := strings.Repeat("x", 100)
	err = validateLifecycleTransition("Active\n", long)
	assert.Error(t, err)
	msg := err.Error()
	assert.Contains(t, msg, `"Active\n"`, "control characters are escaped, not echoed")
	assert.NotContains(t, msg, strings.Repeat("x", 33))
	assert.Contains(t, msg, strings.Repeat("x", 32)+"...")
}

func TestQuoteStatus(t *testing.T) {
	assert.Equal(t, `"Active"`, quoteStatus("Active"))
	assert.Equal(t, `"`+strings.Repeat("é", 32)+`"`, quoteStatus(strings.Repeat("é", 32)), "exactly the limit is untouched")
	assert.Equal(t, `"`+strings.Repeat("é", 32)+`..."`, quoteStatus(strings.Repeat("é", 33)), "truncated on runes, not bytes")
}
