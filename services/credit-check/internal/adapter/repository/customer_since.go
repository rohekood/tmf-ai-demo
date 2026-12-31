package repository

import (
	"context"
	"time"

	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/services/credit-check/internal/core/domain"
	"tmf/services/credit-check/internal/core/ports"
)

type customerSinceRepo struct {
	db   *gorm.DB
	keys *erasure.Keys
}

// NewCustomerSinceStore returns the PostgreSQL store of the customer-since dates learned from the
// customer events. keys turn a customer id into the customer_ref of the tombstone ledger, which the
// store checks before every write (PERSONAL_DATA.md 4.5).
func NewCustomerSinceStore(db *gorm.DB, keys *erasure.Keys) ports.CustomerSinceStore {
	return &customerSinceRepo{db: db, keys: keys}
}

// RecordCustomerSince implements ports.CustomerSinceStore as one upsert that keeps the earliest
// date: an operator-seeded earlier date is never overwritten, and a row whose date would not
// change is not touched, so a redelivered event writes (and audits) nothing. A customer in the
// tombstone ledger is skipped (the erase must not be undone by a late event); the erase takes the
// same per-customer lock, so an event racing the erase either commits first and is erased, or sees
// the ledger. A row restricted by an erasure is never updated, ledger or not.
func (r *customerSinceRepo) RecordCustomerSince(ctx context.Context, customerID string, since time.Time) error {
	customerID = domain.CanonicalCustomerID(customerID)
	ref := r.keys.CustomerRef(customerID)
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockCustomer(tx, ref); err != nil {
			return err
		}
		erased, err := customerErased(tx, ref)
		if err != nil || erased {
			return err
		}
		return tx.Exec(`
			INSERT INTO credit_history (customer_id, customer_since) VALUES (?, ?)
			ON CONFLICT (customer_id) DO UPDATE
			SET customer_since = EXCLUDED.customer_since, updated_at = CURRENT_TIMESTAMP
			WHERE credit_history.erasure_requested_at IS NULL
			  AND (credit_history.customer_since IS NULL OR credit_history.customer_since > EXCLUDED.customer_since)`,
			customerID, since).Error
	})
}
