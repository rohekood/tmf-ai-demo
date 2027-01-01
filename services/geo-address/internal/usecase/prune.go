package usecase

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"tmf/services/geo-address/internal/core/ports"
)

// PruneRegister is the retention job of the address register: it deletes the addresses not
// validated or read for the retention period.
type PruneRegister struct {
	pruner ports.Pruner
	logger *slog.Logger
}

// NewPruneRegister wires the job.
func NewPruneRegister(pruner ports.Pruner, logger *slog.Logger) *PruneRegister {
	return &PruneRegister{pruner: pruner, logger: logger}
}

// Run prunes once. The log line holds a count, never an address.
func (p *PruneRegister) Run(ctx context.Context) error {
	n, err := p.pruner.Prune(ctx)
	if n > 0 {
		p.logger.InfoContext(ctx, "expired addresses deleted", "rows", n)
	}
	if err != nil {
		return fmt.Errorf("prune address register: %w", err)
	}
	return nil
}

// RunEvery prunes at start and then every interval until ctx ends. A failed run is logged and
// tried again at the next tick: the job is idempotent.
func (p *PruneRegister) RunEvery(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := p.Run(ctx); err != nil && ctx.Err() == nil {
			p.logger.ErrorContext(ctx, "address retention job failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
