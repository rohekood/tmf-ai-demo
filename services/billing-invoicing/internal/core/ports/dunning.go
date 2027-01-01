package ports

import (
	"context"
	"time"

	"tmf/services/billing-invoicing/internal/core/domain"
)

// DunningRepository stores which bills are overdue and what was done about them. Every write takes
// the context's transaction (TransactionManager.Run) and is a guarded, idempotent move, so two
// replicas working the same bill change it once and the one that lost the race sees false.
type DunningRepository interface {
	// NewOverdue returns up to limit bills billed at or before billedBefore that owe money, are not
	// a bill made before collection existed (failure reason predatesCollection) and have no dunning
	// record yet, oldest first.
	NewOverdue(ctx context.Context, billedBefore time.Time, limit int) ([]domain.DunningCase, error)
	// OpenCases returns up to limit overdue records, and resolved ones whose bill owes money again,
	// whose bill id is greater than afterBillID (empty: from the start), ordered by bill id. The
	// caller pages by passing the last id of a page until a page has fewer than limit cases, so a
	// large backlog is never loaded at once.
	OpenCases(ctx context.Context, afterBillID string, limit int) ([]domain.DunningCase, error)
	// StartDunning records the bill as overdue since c.OverdueAt; false when it already has a record.
	StartDunning(ctx context.Context, c domain.DunningCase, now time.Time) (bool, error)
	// Reopen moves a resolved record back to overdue (its bill owes money again) and clears the
	// suspension request, so a new one can be made; false when it is not resolved.
	Reopen(ctx context.Context, billID string, now time.Time) (bool, error)
	// Resolve moves an overdue record to resolved; false when it is not overdue. It also returns how
	// many other bills of the billing account are still overdue.
	Resolve(ctx context.Context, billingAccountID, billID string, now time.Time) (bool, int, error)
	// RecordReminder sets the reminders sent to number if it is still sent (the count the caller
	// read): false when another replica got there first or the record is not overdue.
	RecordReminder(ctx context.Context, billID string, sent, number int, now time.Time) (bool, error)
	// RequestSuspension stamps the suspension request of an overdue record that has none; false
	// otherwise.
	RequestSuspension(ctx context.Context, billID string, now time.Time) (bool, error)
}

// DunningPublisher records the events about overdue bills in the transactional outbox, on the
// transaction of the state change (call it inside TransactionManager.Run).
type DunningPublisher interface {
	PublishDunning(ctx context.Context, evt domain.DunningEvent) error
}
