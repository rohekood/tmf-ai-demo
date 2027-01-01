package usecase

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"tmf/services/geo-address/internal/core/ports"
)

// PruneRegister is the retention job of the service: it deletes the addresses not validated or
// read for the retention period and, with Also, the stored answers older than it.
type PruneRegister struct {
	steps  []pruneStep
	logger *slog.Logger
}

// pruneStep is one thing the job prunes: what it is called in the log and in errors.
type pruneStep struct {
	what   string
	pruner ports.Pruner
}

// NewPruneRegister wires the job.
func NewPruneRegister(pruner ports.Pruner, logger *slog.Logger) *PruneRegister {
	return &PruneRegister{steps: []pruneStep{{what: "addresses", pruner: pruner}}, logger: logger}
}

// Also has the job prune what too, after the addresses (for instance "validations and checks").
// A step that fails does not stop the ones after it.
func (p *PruneRegister) Also(what string, pruner ports.Pruner) *PruneRegister {
	p.steps = append(p.steps, pruneStep{what: what, pruner: pruner})
	return p
}

// Run prunes once. The log line holds a count, never an address. Every step runs; the error
// joins those of the steps that failed.
func (p *PruneRegister) Run(ctx context.Context) error {
	var errs []error
	for _, st := range p.steps {
		n, err := st.pruner.Prune(ctx)
		if n > 0 {
			p.logger.InfoContext(ctx, "expired "+st.what+" deleted", "rows", n)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("prune %s: %w", st.what, err))
		}
	}
	return errors.Join(errs...)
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
