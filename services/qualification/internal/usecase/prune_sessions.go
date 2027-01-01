package usecase

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"tmf/services/qualification/internal/core/ports"
)

// PruneSessions is the retention job of the service: it deletes the qualification sessions that
// expired longer ago than the grace period.
type PruneSessions struct {
	pruner ports.SessionPruner
	logger *slog.Logger
}

// NewPruneSessions wires the job.
func NewPruneSessions(pruner ports.SessionPruner, logger *slog.Logger) *PruneSessions {
	return &PruneSessions{pruner: pruner, logger: logger}
}

// Run prunes once. The log line holds a count, never an address.
func (p *PruneSessions) Run(ctx context.Context) error {
	n, err := p.pruner.Prune(ctx)
	if n > 0 {
		p.logger.InfoContext(ctx, "expired qualification sessions deleted", "rows", n)
	}
	if err != nil {
		return fmt.Errorf("prune sessions: %w", err)
	}
	return nil
}

// RunEvery prunes at start and then every interval until ctx ends. A failed run is logged and
// tried again at the next tick: the job is idempotent.
func (p *PruneSessions) RunEvery(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := p.Run(ctx); err != nil && ctx.Err() == nil {
			p.logger.ErrorContext(ctx, "session retention job failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
