// Package ports declares what the use cases need from the outside and what they offer the adapters.
package ports

import (
	"context"

	"tmf/services/rating/internal/core/domain"
)

// Repository stores the charge records. Every write takes the context's transaction
// (TransactionManager.Run), so the audit trigger records who changed what.
type Repository interface {
	// CreateCharges inserts the charges that are not stored yet and returns how many it inserted.
	// A charge is stored when its (order, item, type) already has a record: it is skipped, never
	// replaced, so a redelivered order changes nothing.
	CreateCharges(ctx context.Context, charges []domain.Charge) (inserted int64, err error)
	GetCharge(ctx context.Context, id string) (domain.Charge, error)
	// ListCharges returns the customer's charges, newest first, and their total.
	ListCharges(ctx context.Context, customerID string, offset, limit int) ([]domain.Charge, int64, error)
}

// TransactionManager runs fn in one database transaction.
type TransactionManager interface {
	Run(ctx context.Context, fn func(ctx context.Context) error) error
}

// Rating is what the event handler and the REST handlers call.
type Rating interface {
	// RateOrder rates a completed order into charge records, once per order item and charge type.
	RateOrder(ctx context.Context, e domain.OrderEvent) error
	GetCharge(ctx context.Context, id string) (domain.Charge, error)
	ListCharges(ctx context.Context, customerID string, offset, limit int) ([]domain.Charge, int64, error)
}
