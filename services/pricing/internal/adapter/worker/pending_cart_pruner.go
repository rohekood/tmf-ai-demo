package worker

import (
	"context"
	"log/slog"
	"time"

	"tmf/services/pricing/internal/core/ports"
)

// PendingCartPruner periodically deletes pending carts nobody completed: a cart that is still
// waiting for a replica row after the ttl was abandoned (a cart that changes is rewritten with a
// fresh timestamp, one that is priced is deleted at once), so its row is dead weight.
type PendingCartPruner struct {
	repo     ports.Repository
	ttl      time.Duration
	interval time.Duration
}

// NewPendingCartPruner prunes every interval the pending carts last written more than ttl ago.
func NewPendingCartPruner(repo ports.Repository, ttl, interval time.Duration) *PendingCartPruner {
	return &PendingCartPruner{repo: repo, ttl: ttl, interval: interval}
}

// Start prunes once, then on every tick, until ctx ends.
func (p *PendingCartPruner) Start(ctx context.Context) {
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

func (p *PendingCartPruner) prune(ctx context.Context) {
	removed, err := p.repo.PrunePendingCarts(ctx, time.Now().Add(-p.ttl))
	if err != nil {
		slog.Error("pruning pending carts failed", "error", err)
		return
	}
	if removed > 0 {
		slog.Info("pruned abandoned pending carts", "count", removed)
	}
}
