// Package repository is the PostgreSQL adapter of ports.HistoryStore.
package repository

import (
	"context"

	"gorm.io/gorm"

	"tmf/services/credit-check/internal/core/domain"
	"tmf/services/credit-check/internal/core/ports"
)

type postgresRepo struct{ db *gorm.DB }

// NewHistoryStore returns the PostgreSQL credit-history store. The service only reads it: the
// history is written by the platform operator, never through the service.
func NewHistoryStore(db *gorm.DB) ports.HistoryStore { return &postgresRepo{db: db} }

// Find implements ports.HistoryStore: a customer with no row has a clean history.
func (r *postgresRepo) Find(ctx context.Context, customerID string) (domain.CreditHistory, error) {
	// Find with a limit, not First: a missing row is the normal case and must not be logged as an
	// error.
	var rows []CreditHistoryTable
	if err := r.db.WithContext(ctx).Limit(1).Find(&rows, "customer_id = ?", domain.CanonicalCustomerID(customerID)).Error; err != nil {
		return domain.CreditHistory{}, err
	}
	if len(rows) == 0 {
		return domain.CreditHistory{}, nil
	}
	row := rows[0]
	h := domain.CreditHistory{DefaultsLast24Months: row.DefaultsLast24Months, ArrearsAmount: row.ArrearsAmount}
	if row.CustomerSince != nil {
		h.CustomerSince = *row.CustomerSince
	}
	return h, nil
}
