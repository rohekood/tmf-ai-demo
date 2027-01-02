package worker

import (
	"context"
	"log/slog"
	"time"
)

// RetentionStore is what the retention job needs from the repository.
type RetentionStore interface {
	PruneCarts(ctx context.Context, cutoff time.Time, batch, maxCarts int) (carts, items int64, err error)
	PruneLedger(ctx context.Context, retention time.Duration) (int64, error)
}

// RetentionJob deletes the abandoned carts and the old rows of the tombstone ledger, at start and on
// every tick. A failure is logged, never returned: the next tick retries.
type RetentionJob struct {
	store RetentionStore
	// CartGrace is how long after its last validity or edit a cart is kept.
	CartGrace time.Duration
	// LedgerRetention is how long a ledger row is kept; zero keeps them (not configured).
	LedgerRetention time.Duration
	// Batch is the most carts one transaction deletes.
	Batch int
	// MaxCarts is the most carts one pass deletes; what is left waits for the next tick.
	MaxCarts int
	Interval time.Duration
	now      func() time.Time
}

// NewRetentionJob builds the job; see the fields for what it is set by.
func NewRetentionJob(store RetentionStore, cartGrace, ledgerRetention time.Duration, batch, maxCarts int, interval time.Duration) *RetentionJob {
	return &RetentionJob{store: store, CartGrace: cartGrace, LedgerRetention: ledgerRetention, Batch: batch, MaxCarts: maxCarts, Interval: interval, now: time.Now}
}

// Start prunes once, then on every tick, until ctx ends.
func (j *RetentionJob) Start(ctx context.Context) {
	j.Prune(ctx)
	ticker := time.NewTicker(j.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			j.Prune(ctx)
		}
	}
}

// Prune runs one pass.
func (j *RetentionJob) Prune(ctx context.Context) {
	carts, items, err := j.store.PruneCarts(ctx, j.now().Add(-j.CartGrace), j.Batch, j.MaxCarts)
	if err != nil {
		slog.ErrorContext(ctx, "pruning abandoned carts failed", "error", err, "carts", carts, "cartItems", items)
	} else if carts > 0 {
		slog.InfoContext(ctx, "pruned abandoned carts", "carts", carts, "cartItems", items)
	}
	if j.LedgerRetention <= 0 {
		return
	}
	rows, err := j.store.PruneLedger(ctx, j.LedgerRetention)
	if err != nil {
		slog.ErrorContext(ctx, "pruning the erasure ledger failed", "error", err)
	} else if rows > 0 {
		slog.InfoContext(ctx, "pruned the erasure ledger", "rows", rows)
	}
}
