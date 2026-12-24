// Package ports declares what the use cases need from the outside: the order repository.
package ports

import (
	"context"
	"time"

	"tmf/services/order-management/internal/core/domain"
)

// Repository is the secondary port: the orders and the transactional outbox.
type Repository interface {
	// CreateOrder stores order unless an order already exists for its SagaID, and in the same
	// transaction queues the outbox event built by created for the order that holds that saga:
	// the new one, or the existing one on a redelivery (the reply is repeated, at-least-once, unless an earlier reply for the saga is still unpublished).
	CreateOrder(ctx context.Context, order domain.ProductOrder, created func(domain.ProductOrder) domain.OutboxEvent) (domain.ProductOrder, error)
	// CancelOrder cancels the order with the id and in the same transaction queues the outbox
	// event built by answer for the result: CancelResultCancelled (it was not cancelled and is
	// now), CancelResultAlreadyCancelled (nothing changed) or CancelResultNotFound (no such
	// order). The event is queued in every case and the call is idempotent. at is the cancel time
	// stamped on the order (updated_at), so it agrees with the clock behind the event.
	CancelOrder(ctx context.Context, orderID string, at time.Time, answer func(result string) domain.OutboxEvent) error
	// CompleteOrder completes the acknowledged order with the id and in the same transaction
	// queues the outbox event built by completed for it (from the stored order, which carries the
	// customer and the items). It returns domain.CompleteResultCompleted for that transition,
	// domain.CompleteResultAlreadyCompleted for a completed order and domain.CompleteResultCancelled
	// for a cancelled one (both: nothing changes and nothing is queued), or domain.ErrNotFound. The
	// order row is locked, so concurrent calls cannot both queue the event. at is the completion time
	// stamped on the order (updated_at).
	CompleteOrder(ctx context.Context, orderID string, at time.Time, completed func(domain.ProductOrder) domain.OutboxEvent) (string, error)
	// GetOrder returns the order with the id, or domain.ErrNotFound.
	GetOrder(ctx context.Context, id string) (domain.ProductOrder, error)
	// ListOrders returns orders newest first.
	ListOrders(ctx context.Context, offset, limit int) ([]domain.ProductOrder, error)
	// PruneOutbox deletes the PUBLISHED outbox rows created before the cutoff and returns how many
	// it removed; PENDING rows are never deleted.
	PruneOutbox(ctx context.Context, before time.Time) (int64, error)
}

// OrderUseCase is the primary port.
type OrderUseCase interface {
	// CreateOrder handles cmd.order.management.create: it stores the order and queues
	// evt.order.management.created {sagaId, orderId}.
	CreateOrder(ctx context.Context, cmd domain.CreateCommand) error
	// CancelOrder handles cmd.order.management.cancel: it cancels the order idempotently and
	// queues evt.order.management.cancelled {sagaId, orderId, result}.
	CancelOrder(ctx context.Context, cmd domain.CancelCommand) error
	// CompleteOrder handles evt.order.saga.status.changed with status COMPLETED: it completes the
	// order idempotently and queues evt.order.management.completed {sagaId, orderId, cartId,
	// customerId, items}. An unknown order is domain.ErrNotFound.
	CompleteOrder(ctx context.Context, cmd domain.CompleteCommand) error
	GetOrder(ctx context.Context, id string) (domain.ProductOrder, error)
	ListOrders(ctx context.Context, offset, limit int) ([]domain.ProductOrder, error)
}
