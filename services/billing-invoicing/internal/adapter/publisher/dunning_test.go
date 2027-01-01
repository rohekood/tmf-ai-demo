package publisher_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/billing-invoicing/internal/adapter/publisher"
	"tmf/services/billing-invoicing/internal/adapter/repository"
	"tmf/services/billing-invoicing/internal/core/domain"
)

func publishDunning(t *testing.T, db *gorm.DB, e domain.DunningEvent) error {
	t.Helper()
	return repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
		return publisher.NewOutboxPublisher().PublishDunning(ctx, e)
	})
}

func TestPublishDunning_WritesOneOutboxRowPerEventWithItsRoutingKeyAndPayload(t *testing.T) {
	db := newDB(t)
	at := time.Date(2027, 2, 1, 10, 0, 0, 0, time.UTC)
	base := domain.DunningEvent{
		BillID: "5b1f4c52-0000-4000-8000-000000000001", BillingAccountID: "c1", Currency: "EUR", AmountDue: 1205,
		OverdueAt: at.Add(-72 * time.Hour), DaysOverdue: 3, OccurredAt: at,
	}
	for kind, want := range map[string]string{
		domain.DunningEventOverdue: "evt.bill.overdue", domain.DunningEventReminder: "evt.bill.reminder",
		domain.DunningEventSuspension: "evt.bill.suspension.requested", domain.DunningEventResolved: "evt.bill.overdue.resolved",
	} {
		e := base
		e.Kind, e.ReminderNumber, e.SuspensionRequested, e.RemainingOverdueBills = kind, 2, true, 1
		require.NoError(t, publishDunning(t, db, e), kind)

		var row repository.OutboxEventModel
		require.NoError(t, db.Where("routing_key = ?", want).First(&row).Error, kind)
		var got map[string]any
		require.NoError(t, json.Unmarshal(row.Payload, &got))
		assert.Equal(t, "12.05", got["amountDue"], kind)
		assert.Equal(t, "c1", got["customerId"], kind)
		assert.Equal(t, "c1", got["billingAccountId"], kind)
		assert.Equal(t, "2027-01-29T10:00:00Z", got["overdueAt"], kind)
		assert.Equal(t, "2027-02-01T10:00:00Z", got["occurredAt"], kind)
		assert.EqualValues(t, 3, got["daysOverdue"], kind)
		assert.NotContains(t, got, "name", "no personal data")
		if kind == domain.DunningEventReminder {
			assert.EqualValues(t, 2, got["reminderNumber"])
		} else {
			assert.NotContains(t, got, "reminderNumber", kind)
		}
		if kind == domain.DunningEventResolved {
			assert.Equal(t, true, got["suspensionRequested"])
			assert.EqualValues(t, 1, got["remainingOverdueBills"])
		} else {
			assert.NotContains(t, got, "suspensionRequested", kind)
			assert.NotContains(t, got, "remainingOverdueBills", kind)
		}
	}
}

func TestPublishDunning_ResolvedKeepsExplicitZeros(t *testing.T) {
	db := newDB(t)
	require.NoError(t, publishDunning(t, db, domain.DunningEvent{Kind: domain.DunningEventResolved, BillID: "b", BillingAccountID: "c1", Currency: "EUR"}))
	var row repository.OutboxEventModel
	require.NoError(t, db.Where("routing_key = ?", "evt.bill.overdue.resolved").First(&row).Error)
	var got map[string]any
	require.NoError(t, json.Unmarshal(row.Payload, &got))
	assert.Equal(t, false, got["suspensionRequested"])
	assert.EqualValues(t, 0, got["remainingOverdueBills"], "zero remaining is said, not omitted: it is what lets the consumer lift the suspension")
}

func TestPublishDunning_RefusesAnUnknownKindAndNeedsATransaction(t *testing.T) {
	db := newDB(t)
	assert.ErrorContains(t, publishDunning(t, db, domain.DunningEvent{Kind: "bogus"}), "unknown dunning event kind")
	assert.ErrorIs(t, publisher.NewOutboxPublisher().PublishDunning(context.Background(), domain.DunningEvent{Kind: domain.DunningEventOverdue}), repository.ErrNoTransaction)
}
