// Package outbox holds the outbox helpers shared by the services that use the transactional
// outbox pattern.
package outbox

import (
	"context"
	"log/slog"
	"time"
)

// Store is what the Pruner needs from a service's repository.
type Store interface {
	// PruneOutbox deletes the PUBLISHED outbox rows created before the cutoff and returns how many
	// it removed; PENDING rows are never deleted.
	PruneOutbox(ctx context.Context, before time.Time) (int64, error)
}

// Pruner periodically deletes the PUBLISHED outbox rows older than the retention: the relay never
// deletes what it published, so without it outbox_events grows for ever. PENDING rows are never
// touched, however old.
type Pruner struct {
	store     Store
	retention time.Duration
	interval  time.Duration
}

// NewPruner prunes every interval the PUBLISHED rows created more than retention ago.
func NewPruner(store Store, retention, interval time.Duration) *Pruner {
	return &Pruner{store: store, retention: retention, interval: interval}
}

// Start prunes once, then on every tick, until ctx ends.
func (p *Pruner) Start(ctx context.Context) {
	p.Prune(ctx)
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.Prune(ctx)
		}
	}
}

// Prune runs one pruning pass: a failure is logged, never returned, so the next tick retries. A pass
// cut short because ctx ended is a clean stop, not a failure, and is not logged as an error.
func (p *Pruner) Prune(ctx context.Context) {
	removed, err := p.store.PruneOutbox(ctx, time.Now().Add(-p.retention))
	if err != nil {
		if ctx.Err() != nil {
			// The service is shutting down mid-pass: the cancelled context is the cause, not a
			// failure, and the next start prunes what is left.
			slog.Debug("outbox prune stopped by shutdown", "error", err)
			return
		}
		slog.Error("pruning published outbox rows failed", "error", err)
		return
	}
	if removed > 0 {
		slog.Info("pruned published outbox rows", "count", removed)
	}
}
