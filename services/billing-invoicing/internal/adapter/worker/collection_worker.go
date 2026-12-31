package worker

import (
	"context"
	"log/slog"
	"time"
)

// Collector is one pass over the collections that are due (usecase.Service.CollectDue).
type Collector interface {
	CollectDue(ctx context.Context) (claimed int, err error)
}

// CollectionWorker charges the issued bills: every interval it runs passes of the collector until
// one finds nothing due. Every replica runs one; the claim (FOR UPDATE SKIP LOCKED, leased) shares
// the work between them without charging a bill twice.
type CollectionWorker struct {
	collector Collector
	interval  time.Duration
}

// NewCollectionWorker returns a worker that looks for due collections every interval.
func NewCollectionWorker(c Collector, interval time.Duration) *CollectionWorker {
	return &CollectionWorker{collector: c, interval: interval}
}

// Start works until ctx ends (it returns then, after the pass in progress): one pass at once, so a
// restart picks up what a dead replica left, then one every interval.
func (w *CollectionWorker) Start(ctx context.Context) {
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	for {
		w.drain(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// drain runs passes while they find work and stops at the first that finds none or fails (the
// failure is logged; the next tick tries again).
func (w *CollectionWorker) drain(ctx context.Context) {
	for ctx.Err() == nil {
		n, err := w.collector.CollectDue(ctx)
		if err != nil {
			slog.ErrorContext(ctx, "bill collection pass failed", "error", err)
			return
		}
		if n == 0 {
			return
		}
	}
}
