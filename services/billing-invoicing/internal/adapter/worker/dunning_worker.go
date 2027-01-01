package worker

import (
	"context"
	"log/slog"
	"time"
)

// Dunner is one pass over the overdue bills (usecase.Service.DunningPass).
type Dunner interface {
	DunningPass(ctx context.Context) (moved int, err error)
}

// DunningWorker works the overdue bills: one pass at once and then one every interval. Every
// replica may run one: each step is a guarded write, so a bill is reminded once per number.
type DunningWorker struct {
	dunner   Dunner
	interval time.Duration
}

// NewDunningWorker returns a worker that makes a pass every interval.
func NewDunningWorker(d Dunner, interval time.Duration) *DunningWorker {
	return &DunningWorker{dunner: d, interval: interval}
}

// Start works until ctx ends (it returns then, after the pass in progress).
func (w *DunningWorker) Start(ctx context.Context) {
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	for {
		if moved, err := w.dunner.DunningPass(ctx); err != nil {
			slog.ErrorContext(ctx, "dunning pass failed", "error", err)
		} else if moved > 0 {
			slog.InfoContext(ctx, "dunning pass", "moved", moved)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
