package usecase

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"tmf/services/account-payment/internal/core/ports"
)

// PurgeErased is the retention job of the payments and billing accounts a customer's erasure
// anonymised: it deletes them when their legal period has passed (PERSONAL_DATA.md 4.7).
type PurgeErased struct {
	store  ports.RetentionStore
	months int
	logger *slog.Logger
}

// NewPurgeErased wires the job; months is the retention period (ACCOUNT_PAYMENT_RETENTION_MONTHS).
func NewPurgeErased(store ports.RetentionStore, months int, logger *slog.Logger) *PurgeErased {
	return &PurgeErased{store: store, months: months, logger: logger}
}

// Run purges once.
func (p *PurgeErased) Run(ctx context.Context) error {
	res, err := p.store.PurgeErased(ctx, p.months)
	if err != nil {
		return fmt.Errorf("purge erased payments: %w", err)
	}
	if res.Payments+res.Accounts > 0 {
		p.logger.InfoContext(ctx, "anonymised payment records deleted after the legal period",
			"payments", res.Payments, "accounts", res.Accounts)
	}
	return nil
}

// RunEvery purges at start and then every interval until ctx ends. A failed run is logged and tried
// again at the next tick: the job is idempotent.
func (p *PurgeErased) RunEvery(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := p.Run(ctx); err != nil && ctx.Err() == nil {
			p.logger.ErrorContext(ctx, "retention job failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
