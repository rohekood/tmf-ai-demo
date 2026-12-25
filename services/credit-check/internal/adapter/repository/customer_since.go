package repository

import (
	"context"
	"time"

	"gorm.io/gorm"

	"tmf/services/credit-check/internal/core/ports"
)

type customerSinceRepo struct{ db *gorm.DB }

// NewCustomerSinceStore returns the PostgreSQL store of the customer-since dates learned from the
// customer events.
func NewCustomerSinceStore(db *gorm.DB) ports.CustomerSinceStore { return &customerSinceRepo{db: db} }

// RecordCustomerSince implements ports.CustomerSinceStore as one upsert that keeps the earliest
// date: an operator-seeded earlier date is never overwritten, and a row whose date would not
// change is not touched, so a redelivered event writes (and audits) nothing.
func (r *customerSinceRepo) RecordCustomerSince(ctx context.Context, customerID string, since time.Time) error {
	return r.db.WithContext(ctx).Exec(`
		INSERT INTO credit_history (customer_id, customer_since) VALUES (?, ?)
		ON CONFLICT (customer_id) DO UPDATE
		SET customer_since = EXCLUDED.customer_since, updated_at = CURRENT_TIMESTAMP
		WHERE credit_history.customer_since IS NULL OR credit_history.customer_since > EXCLUDED.customer_since`,
		customerID, since).Error
}
