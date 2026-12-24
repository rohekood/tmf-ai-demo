// Package ports declares what the use cases need from the outside: the order repository.
package ports

import (
	"context"

	"tmf/services/order-management/internal/core/domain"
)

// Repository is the secondary port: the orders and the transactional outbox.
type Repository interface {
	// CreateOrder stores order unless an order already exists for its SagaID, and in the same
	// transaction queues the outbox event built by created for the order that holds that saga:
	// the new one, or the existing one on a redelivery (the reply is repeated, at-least-once).
	CreateOrder(ctx context.Context, order domain.ProductOrder, created func(domain.ProductOrder) domain.OutboxEvent) (domain.ProductOrder, error)
	// GetOrder returns the order with the id, or domain.ErrNotFound.
	GetOrder(ctx context.Context, id string) (domain.ProductOrder, error)
	// ListOrders returns orders newest first.
	ListOrders(ctx context.Context, offset, limit int) ([]domain.ProductOrder, error)
}

// OrderUseCase is the primary port.
type OrderUseCase interface {
	// CreateOrder handles cmd.order.management.create: it stores the order and queues
	// evt.order.management.created {sagaId, orderId}.
	CreateOrder(ctx context.Context, cmd domain.CreateCommand) error
	GetOrder(ctx context.Context, id string) (domain.ProductOrder, error)
	ListOrders(ctx context.Context, offset, limit int) ([]domain.ProductOrder, error)
}
