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
	// customer's products. total is the number of products matching the filter, ignoring paging.
	ListProducts(ctx context.Context, customerID string, offset, limit int) (products []domain.Product, total int, err error)
	// AddPendingOrder records a completed order whose products are still missing; recording it
	// again only refreshes the error.
	AddPendingOrder(ctx context.Context, orderID, sagaID, cause string) error
	// ListPendingOrders returns up to limit pending orders, least recently attempted first
	// (so a row that keeps failing does not hold back newer ones).
	ListPendingOrders(ctx context.Context, limit int) ([]domain.PendingOrder, error)
	// DeletePendingOrder forgets a pending order (its products exist, or it can never succeed).
	DeletePendingOrder(ctx context.Context, orderID string) error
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
	// ListProducts returns one page of products and the total matching the filter.
	ListProducts(ctx context.Context, customerID string, offset, limit int) (products []domain.Product, total int, err error)
	// ReconcilePending retries up to limit orders whose products could not be created when their
	// event was handled (an Order Management outage longer than the consumer's retries) and
	// returns how many now have their products.
	ReconcilePending(ctx context.Context, limit int) (int, error)
}
