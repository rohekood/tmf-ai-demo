package worker

import (
	"context"
	"log/slog"
	"time"

	"tmf/services/quote/internal/core/ports"
)

// CartReplicaPruner periodically deletes the replica rows (priced carts and cart versions) of
// carts that were not written for the ttl: a cart that is closed or abandoned is never written
// again (no cart-closed event exists), while an active cart is rewritten on every change, so a
// row older than the ttl is dead weight. Quotes already created are snapshots and are not touched.
type CartReplicaPruner struct {
	repo     ports.Repository
	ttl      time.Duration
	interval time.Duration
}

// NewCartReplicaPruner prunes every interval the replica rows last written more than ttl ago.
func NewCartReplicaPruner(repo ports.Repository, ttl, interval time.Duration) *CartReplicaPruner {
	return &CartReplicaPruner{repo: repo, ttl: ttl, interval: interval}
}

// Start prunes once, then on every tick, until ctx ends.
func (p *CartReplicaPruner) Start(ctx context.Context) {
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

func (p *CartReplicaPruner) prune(ctx context.Context) {
	removed, err := p.repo.PruneCartReplicas(ctx, time.Now().Add(-p.ttl))
	if err != nil {
		slog.Error("pruning cart replicas failed", "error", err)
		return
	}
	if removed > 0 {
		slog.Info("pruned replica rows of closed or abandoned carts", "count", removed)
	}
}
