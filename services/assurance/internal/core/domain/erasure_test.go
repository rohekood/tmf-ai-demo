package domain_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"tmf/services/assurance/internal/core/domain"
)

func TestCanonicalCustomerID(t *testing.T) {
	assert.Equal(t, "0a1b2c3d-0000-4000-8000-abcdef012345", domain.CanonicalCustomerID(" 0A1B2C3D-0000-4000-8000-ABCDEF012345 "))
	assert.Equal(t, "Customer-7", domain.CanonicalCustomerID(" Customer-7 "), "an id that is not a uuid is used as given, trimmed")
}

func TestNewTicket_StoresTheCanonicalCustomerID(t *testing.T) {
	tk := domain.NewTicket(domain.TicketRequest{Name: "n", CustomerID: "0A1B2C3D-0000-4000-8000-ABCDEF012345"}, time.Now())
	assert.Equal(t, "0a1b2c3d-0000-4000-8000-abcdef012345", tk.CustomerID)
}

func TestTicket_AnonymiseKeepsTheOperationalRecord(t *testing.T) {
	now := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	tk := domain.Ticket{
		ID: "id", Name: "Call Jane Doe", Description: "12 Main Street", Resolution: "called", StatusChangeReason: "Jane asked",
		CustomerID: "cust-1", OrderID: "o-1", ServiceOrderID: "so-1", SagaID: "s-1", Status: domain.StatusResolved, ResolutionCode: "approved", CreatedAt: now,
	}

	tk.Anonymise("erased-1")

	assert.Equal(t, domain.Ticket{
		ID: "id", CustomerID: "erased-1", OrderID: "o-1", ServiceOrderID: "so-1", SagaID: "s-1", Status: domain.StatusResolved,
		ResolutionCode: "approved", CreatedAt: now,
	}, tk)
}

func TestErasureResult(t *testing.T) {
	assert.False(t, domain.ErasureResult{}.Found())
	for _, r := range []domain.ErasureResult{{Tickets: 1}, {AuditRows: 1}, {OutboxRows: 1}} {
		assert.True(t, r.Found())
	}
	assert.Equal(t, map[string]int64{"trouble_tickets": 1, "audit.logged_actions": 2, "outbox_events": 3},
		domain.ErasureResult{Tickets: 1, AuditRows: 2, OutboxRows: 3}.Counts())
}
