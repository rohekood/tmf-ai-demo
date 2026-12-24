package worker

import (
	"context"
	"log/slog"
	"time"

	"tmf/services/order-management/internal/core/ports"
)

// OutboxPruner periodically deletes the PUBLISHED outbox rows older than the retention: the relay
// never deletes what it published, so without it outbox_events grows by one row per order
// created or cancelled for ever. PENDING rows are never touched, however old.
type OutboxPruner struct {
	repo      ports.Repository
	retention time.Duration
	interval  time.Duration
}

// NewOutboxPruner prunes every interval the PUBLISHED rows created more than retention ago.
func NewOutboxPruner(repo ports.Repository, retention, interval time.Duration) *OutboxPruner {
	return &OutboxPruner{repo: repo, retention: retention, interval: interval}
}

// Start prunes once, then on every tick, until ctx ends.
func (p *OutboxPruner) Start(ctx context.Context) {
	p.prune(ctx)
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.prune(ctx)
		}
	}
}

func (p *OutboxPruner) prune(ctx context.Context) {
	removed, err := p.repo.PruneOutbox(ctx, time.Now().Add(-p.retention))
	if err != nil {
		slog.Error("pruning published outbox rows failed", "error", err)
		return
	}
	if removed > 0 {
		slog.Info("pruned published outbox rows", "count", removed)
	}
}
