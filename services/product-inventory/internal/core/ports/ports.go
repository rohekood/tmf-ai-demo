// Package ports declares what the use cases need from the outside: the product repository and
// the source of completed orders.
package ports

import (
	"context"

	"tmf/services/product-inventory/internal/core/domain"
)

// Repository is the secondary port: the stored products.
type Repository interface {
	// CreateProducts stores the products unless a product already exists for the same
	// (OrderID, OrderItemID), so a redelivered event creates nothing twice.
	CreateProducts(ctx context.Context, products []domain.Product) error
	// GetProduct returns the product with the id, or domain.ErrNotFound.
	GetProduct(ctx context.Context, id string) (domain.Product, error)
	// ListProducts returns products newest first; a non-empty customerID keeps only that
	// customer's products.
	ListProducts(ctx context.Context, customerID string, offset, limit int) ([]domain.Product, error)
}

// OrderSource reads a completed order from Order Management.
type OrderSource interface {
	// GetOrder returns the order with the id, or domain.ErrOrderNotFound.
	GetOrder(ctx context.Context, id string) (domain.Order, error)
}

// ProductUseCase is the primary port.
type ProductUseCase interface {
	// OrderCompleted handles evt.order.saga.status.changed: for a COMPLETED saga it creates the
	// order's products; any other status is ignored.
	OrderCompleted(ctx context.Context, evt domain.OrderCompletedEvent) error
	GetProduct(ctx context.Context, id string) (domain.Product, error)
	ListProducts(ctx context.Context, customerID string, offset, limit int) ([]domain.Product, error)
}
