// Package ports declares what the use cases need from the outside: the product repository.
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
	// customer's products. total is the number of products matching the filter, ignoring paging.
	ListProducts(ctx context.Context, customerID string, offset, limit int) (products []domain.Product, total int, err error)
}

// ProductUseCase is the primary port.
type ProductUseCase interface {
	// OrderCompleted handles evt.order.management.completed: it creates the order's products, one
	// per item, idempotently on (order id, order item id).
	OrderCompleted(ctx context.Context, evt domain.OrderCompletedEvent) error
	GetProduct(ctx context.Context, id string) (domain.Product, error)
	// ListProducts returns one page of products and the total matching the filter.
	ListProducts(ctx context.Context, customerID string, offset, limit int) (products []domain.Product, total int, err error)
}
