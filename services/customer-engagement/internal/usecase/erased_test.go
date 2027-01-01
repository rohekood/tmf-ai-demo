package usecase

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/customer-engagement/internal/core/domain"
)

// Every handler that could store data of a customer drops the event of an erased customer: the
// repository says so with domain.ErrCustomerErased (the tombstone ledger, PERSONAL_DATA.md 4.5), the
// event is acknowledged (nil), nothing is sent and the log line names no customer.
func TestEventsOfAnErasedCustomerAreDroppedNotRetried(t *testing.T) {
	ctx := context.Background()
	for name, call := range map[string]func(s *Service, e domain.OrderEvent) error{
		"created":   func(s *Service, e domain.OrderEvent) error { return s.OrderCreated(ctx, e) },
		"completed": func(s *Service, e domain.OrderEvent) error { return s.OrderCompleted(ctx, e) },
		"held":      func(s *Service, e domain.OrderEvent) error { return s.OrderHeld(ctx, e) },
		"cancelled": func(s *Service, e domain.OrderEvent) error {
			e.Result = domain.ResultCancelled
			return s.OrderCancelled(ctx, e)
		},
		"rejected": func(s *Service, e domain.OrderEvent) error {
			e.Decision, e.Result = domain.DecisionRejected, domain.ResultApplied
			return s.OrderReviewed(ctx, e)
		},
		"bill": func(s *Service, e domain.OrderEvent) error {
			return s.BillIssued(ctx, domain.BillEvent{
				BillID: e.OrderID, CustomerID: e.CustomerID, Period: "2026-12", Currency: "EUR",
				Gross: "1.00", AmountDue: "1.00", BillDate: "2026-12-25T10:00:00Z",
			})
		},
	} {
		s, repo, ch := setup()
		repo.createErr = domain.ErrCustomerErased
		logs := captureLog(t)
		e := event(pricedNoVAT)

		require.NoError(t, call(s, e), name)

		assert.Empty(t, ch.sent, name)
		assert.Empty(t, repo.messages, name)
		assert.Empty(t, repo.accruals, name)
		assert.Contains(t, logs.String(), "event of an erased customer dropped", name)
		assert.NotContains(t, logs.String(), e.CustomerID, "%s: the log does not name the customer", name)
	}
}

// The notification comes first: when it finds the customer erased the whole completed event is
// dropped, so the customer is not looked up (an erased customer is unknown to Customer Management,
// which would dead-letter the event and keep its body).
func TestOrderCompleted_OfAnErasedCustomerIsDroppedBeforeTheLookup(t *testing.T) {
	s, repo, _, cs := setupCustomers()
	repo.createErr = domain.ErrCustomerErased

	require.NoError(t, s.OrderCompleted(context.Background(), event(pricedWithVAT)))

	assert.Empty(t, cs.asked, "no lookup")
	assert.Empty(t, repo.deadLetters)
}

// An erase that commits between the notification and the accrual is caught by the accrual's own check.
func TestOrderCompleted_ErasedBetweenTheNotificationAndTheAccrualIsDropped(t *testing.T) {
	s, repo, _, _ := setupCustomers()
	repo.accrueErr = domain.ErrCustomerErased

	require.NoError(t, s.OrderCompleted(context.Background(), event(pricedWithVAT)))

	assert.Empty(t, repo.accruals)
}

// Other errors are still returned for the redelivery.
func TestEventsOfAnErasedCustomer_OtherFailuresStillRetry(t *testing.T) {
	s, repo, _ := setup()
	repo.createErr = errors.New("db")
	assert.EqualError(t, s.OrderCompleted(context.Background(), event(pricedNoVAT)), "db")
}

// The dead letter of an erased customer is not recorded: its body (items, detail) is personal data.
func TestRecordDeadLetter_OfAnErasedCustomerIsDropped(t *testing.T) {
	s, repo, _, _ := setupCustomers()
	repo.saveDLErr = domain.ErrCustomerErased

	require.NoError(t, s.RecordDeadLetter(context.Background(), event(pricedNoVAT), errors.New("x")))

	assert.Empty(t, repo.deadLetters)
}

// A replay of an order whose customer was erased meanwhile is 404, and nothing is credited.
func TestReplay_OfAnErasedCustomerIsNotFound(t *testing.T) {
	ctx := context.Background()
	s, repo, _, _ := setupCustomers()
	e := event(pricedWithVAT)
	e.OrderID = uuid.NewString()
	deadLetterOf(t, s, e, errors.New("x"))
	repo.accrueErr = domain.ErrCustomerErased

	_, err := s.ReplayCompleted(ctx, e.OrderID)

	assert.ErrorIs(t, err, domain.ErrNotFound)
	assert.Empty(t, repo.accruals)
}
