package ports

import (
	"context"
	"time"
)

// CycleRepository stores which billing accounts the periodic bill run has already done for a
// period, and finds the accounts it has still to do.
type CycleRepository interface {
	// CycleAccounts returns up to limit billing accounts this service knows (it recorded an order
	// that completed for them, a product of theirs that ended or a bill of theirs), in id order,
	// whose id is after the given one ("" for the first page) and that have no cycle run for the
	// period yet.
	CycleAccounts(ctx context.Context, period, after string, limit int) ([]string, error)
	// RecordCycleRun stores that the bill run of the account for the period was made (state is the
	// run's state, bills how many bills it made). It is idempotent: a second call, of another
	// replica, changes nothing. Call it in a transaction (TransactionManager.Run).
	RecordCycleRun(ctx context.Context, billingAccountID, period, state string, bills int, at time.Time) error
}
