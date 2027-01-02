package privacy

import (
	"context"
	"log/slog"
	"time"
)

// DefaultRetryInterval is how often the worker looks for requests whose journal append or delete
// is still to run.
const DefaultRetryInterval = 30 * time.Second

// retryBatch bounds one pass; the rest is taken by the next one.
const retryBatch = 50

// RunPending is one pass of the durable retry (PERSONAL_DATA.md 4.11 item 2): every request still
// `committed` is driven to the delete, independent of the caller that recorded it. It returns how many
// requests it looked at and the first error, after trying all of them: one stuck request (an
// unreachable journal) never keeps the others from being erased.
func (s *Service) RunPending(ctx context.Context) (int, error) {
	pending, err := s.store.Runnable(ctx, retryBatch)
	if err != nil {
		return 0, err
	}
	var first error
	for _, req := range pending {
		if err := s.Process(ctx, req.RequestID); err != nil && first == nil {
			first = err
		}
	}
	return len(pending), first
}

// Worker runs RunPending every interval until ctx ends. A failed pass is logged and retried at the
// next tick; the request stays pending, which the gauge and the 72 hour alert report.
func (s *Service) Worker(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	slog.Info("starting erasure retry worker", "interval", interval)
	for {
		select {
		case <-ctx.Done():
			slog.Info("stopping erasure retry worker")
			return
		case <-ticker.C:
			if n, err := s.RunPending(ctx); err != nil {
				slog.Error("erasure retry pass failed", "requests", n, "error", err)
			}
		}
	}
}

// MinLedgerRetention is the floor of the ledger retention (PERSONAL_DATA.md 4.5 item 4, decided
// 2026-12-28): never under 90 days, and a deployer sets at least the backup retention plus 30 days.
const MinLedgerRetention = 90 * 24 * time.Hour

// PruneLedger deletes the completed and voided requests that ended more than retention ago (the
// retention job of the proof of erasure: the same period as the tombstone ledger, PERSONAL_DATA.md
// 4.7). A request that is still committed or deleted is never pruned. It runs as the system user.
func (s *Service) PruneLedger(ctx context.Context, retention time.Duration) (int64, error) {
	var removed int64
	err := s.tm.RunInTransaction(withUser(ctx, s.cfg.SystemUser), func(ctx context.Context) error {
		n, err := s.store.PruneLedger(ctx, s.now().Add(-retention))
		removed = n
		return err
	})
	if err != nil {
		return 0, err
	}
	return removed, nil
}

// LedgerPruner prunes the ledger every interval until ctx ends. A retention of zero or less means
// the deployer has not set one: nothing is pruned and it returns at once. A failed pass is logged and
// retried at the next tick.
func (s *Service) LedgerPruner(ctx context.Context, retention, interval time.Duration) {
	if retention <= 0 {
		slog.Warn("erasure ledger retention is not set: completed and voided requests are kept for ever", "setting", "ERASURE_LEDGER_RETENTION")
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n, err := s.PruneLedger(ctx, retention)
			if err != nil {
				if ctx.Err() != nil {
					return // shutting down mid-pass: a clean stop, not a failure
				}
				slog.Error("erasure ledger prune failed", "error", err)
				continue
			}
			if n > 0 {
				slog.Info("erasure ledger pruned", "removed", n)
			}
		}
	}
}
