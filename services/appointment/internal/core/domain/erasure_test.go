package domain_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"tmf/services/appointment/internal/core/domain"
)

func TestCanonicalCustomerID(t *testing.T) {
	const lower = "0a1b2c3d-0000-4000-8000-abcdef012345"
	for in, want := range map[string]string{
		"0A1B2C3D-0000-4000-8000-ABCDEF012345":          lower,
		" 0A1B2C3D-0000-4000-8000-ABCDEF012345 ":        lower,
		"0a1b2c3d000040008000abcdef012345":              lower,
		"{0A1B2C3D-0000-4000-8000-ABCDEF012345}":        lower,
		"urn:uuid:0A1B2C3D-0000-4000-8000-ABCDEF012345": lower,
		"  Customer-ABC  ":                              "Customer-ABC",
		"":                                              "",
	} {
		assert.Equal(t, want, domain.CanonicalCustomerID(in), "%q", in)
	}
}

func TestErasureResult(t *testing.T) {
	assert.False(t, domain.ErasureResult{}.Found())
	assert.False(t, domain.ErasureResult{Cancelled: 1}.Found(), "a cancel without anonymised rows cannot happen: cancelled counts follow the rows")
	for _, r := range []domain.ErasureResult{{Appointments: 1}, {WorkOrders: 1}, {AuditRows: 1}, {OutboxRows: 1}} {
		assert.True(t, r.Found())
	}
	assert.Equal(t, map[string]int64{"appointments": 1, "appointments_cancelled": 2, "work_orders": 3, "audit.logged_actions": 4, "outbox_events": 5},
		domain.ErasureResult{Appointments: 1, Cancelled: 2, WorkOrders: 3, AuditRows: 4, OutboxRows: 5}.Counts())
}
