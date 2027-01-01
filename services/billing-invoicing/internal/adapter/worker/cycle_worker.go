package worker

import (
	"context"
	"log/slog"
	"time"

	"tmf/services/billing-invoicing/internal/core/domain"
)

// Cycler is one pass of the periodic bill run (usecase.Service.RunCycle).
type Cycler interface {
	RunCycle(ctx context.Context) (domain.CycleResult, error)
}

// CycleWorker makes the periodic bill run: one pass at once and then one every interval. The
// pass does nothing before the cycle day and, after it, only what is not done yet, so a short
// interval costs a read of the accounts left. Every replica may run one: a bill run is idempotent
// and serialised per account.
type CycleWorker struct {
	cycler   Cycler
	interval time.Duration
}

// NewCycleWorker returns a worker that makes a pass every interval.
func NewCycleWorker(c Cycler, interval time.Duration) *CycleWorker {
	return &CycleWorker{cycler: c, interval: interval}
}

// Start works until ctx ends (it returns then, after the pass in progress).
func (w *CycleWorker) Start(ctx context.Context) {
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	for {
		if res, err := w.cycler.RunCycle(ctx); err != nil {
			slog.ErrorContext(ctx, "bill cycle pass failed", "error", err)
		} else if res.Accounts > 0 {
			slog.InfoContext(ctx, "bill cycle pass", "period", res.Period, "accounts", res.Accounts, "failed", res.Failed, "deferred", res.Deferred, "bills", res.Bills)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
