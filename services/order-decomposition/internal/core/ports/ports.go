// Package ports declares what the use case needs from the outside: the decomposition repository.
package ports

import (
	"context"
	"time"

	"tmf/services/order-decomposition/internal/core/domain"
)

// Repository is the secondary port: the stored decompositions and the transactional outbox.
type Repository interface {
	// SaveDecomposition stores d unless one already exists for the same OrderID and, only then and
	// in the same transaction, queues evt (when not nil), so a redelivered event stores and queues
	// nothing twice. It reports whether d was stored.
	SaveDecomposition(ctx context.Context, d domain.Decomposition, evt *domain.OutboxEvent) (bool, error)
	// PruneOutbox deletes the PUBLISHED outbox rows created before the cutoff and returns how many
	// it removed; PENDING rows are never deleted.
	PruneOutbox(ctx context.Context, before time.Time) (int64, error)
}

// DecompositionUseCase is the primary port.
type DecompositionUseCase interface {
	// OrderCompleted handles evt.order.management.completed: it decomposes the order's items and
	// queues cmd.service.order.create (idempotent per order). domain.ErrInvalidEvent marks an
	// event that can never succeed.
	OrderCompleted(ctx context.Context, evt domain.OrderCompletedEvent) error
}
