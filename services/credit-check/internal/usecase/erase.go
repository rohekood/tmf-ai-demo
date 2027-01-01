package usecase

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"tmf/pkg/erasure"
	"tmf/services/credit-check/internal/core/domain"
	"tmf/services/credit-check/internal/core/ports"
)

// serviceName is the service as the erasure confirmation names it.
const serviceName = "credit-check"

// Confirmations publishes the confirmation of an erase (erasure.ConfirmationPublisher).
type Confirmations interface {
	Publish(ctx context.Context, c erasure.Confirmation) error
}

// EraseCustomer is the use case of evt.customer.deleted (docs/architecture/PERSONAL_DATA.md 4).
type EraseCustomer struct {
	store         ports.ErasureStore
	keys          *erasure.Keys
	confirmations Confirmations
	now           func() time.Time
}

// NewEraseCustomer wires the use case. keys turn the customer id into the customer_ref of the
// confirmation, which goes out through confirmations after the erase committed, and again on every
// redelivery (the service has no outbox).
func NewEraseCustomer(store ports.ErasureStore, keys *erasure.Keys, confirmations Confirmations, now func() time.Time) *EraseCustomer {
	return &EraseCustomer{store: store, keys: keys, confirmations: confirmations, now: now}
}

// EraseCustomer implements ports.ErasureUseCase. The outcome is the store's: retained when a
// credit-history row is kept (open arrears or a recent default, 4.7), erased when something was
// deleted, otherwise nothing_found, and on a redelivery the one of the first delivery (the ledger
// keeps it), so a confirmation lost after the commit is answered with the same outcome.
func (u *EraseCustomer) EraseCustomer(ctx context.Context, customerID string) error {
	customerID = domain.CanonicalCustomerID(customerID)
	res, err := u.store.EraseCustomer(ctx, customerID)
	if err != nil {
		return err
	}
	c, err := erasure.NewConfirmation(u.keys, serviceName, customerID, res.Outcome, u.now(), map[string]int64{
		"credit_history":       res.HistoryDeleted,
		"credit_history_kept":  res.HistoryRetained,
		"credit_exemptions":    res.Exemptions,
		"audit.logged_actions": res.AuditRows,
	})
	if err != nil {
		return err
	}
	return u.confirmations.Publish(ctx, c)
}

// PurgeRestricted is the retention job of the credit-history rows kept after an erasure: it deletes
// those nothing justifies any more, or whose retention period has passed.
type PurgeRestricted struct {
	store  ports.RetentionStore
	months int
	logger *slog.Logger
}

// NewPurgeRestricted wires the job; months is the retention period after the erasure request
// (CREDIT_RESTRICTED_RETENTION_MONTHS).
func NewPurgeRestricted(store ports.RetentionStore, months int, logger *slog.Logger) *PurgeRestricted {
	return &PurgeRestricted{store: store, months: months, logger: logger}
}

// Run purges once.
func (p *PurgeRestricted) Run(ctx context.Context) error {
	n, err := p.store.PurgeRestricted(ctx, p.months)
	if err != nil {
		return fmt.Errorf("purge restricted credit history: %w", err)
	}
	if n > 0 {
		p.logger.InfoContext(ctx, "restricted credit history deleted", "rows", n)
	}
	return nil
}

// RunEvery purges at start and then every interval until ctx ends. A failed run is logged and tried
// again at the next tick: the job is idempotent.
func (p *PurgeRestricted) RunEvery(ctx context.Context, interval time.Duration) {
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
