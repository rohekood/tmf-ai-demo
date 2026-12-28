// Package usecase implements the Order Decomposition use case.
package usecase

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"tmf/services/order-decomposition/internal/core/domain"
	"tmf/services/order-decomposition/internal/core/ports"
)

type decompositionUseCase struct {
	repo    ports.Repository
	catalog ports.CatalogStore
	now     func() time.Time
}

// NewDecompositionUseCase returns the use case over its repository, decomposing with the rules of
// the catalog replica.
func NewDecompositionUseCase(repo ports.Repository, catalog ports.CatalogStore) ports.DecompositionUseCase {
	return &decompositionUseCase{repo: repo, catalog: catalog, now: time.Now}
}

// OrderCompleted decomposes the completed order by the catalog's rules and stores the result, queueing the service-order
// command when at least one item decomposed (idempotent per order: the repository keeps the first
// decomposition and queues the command with it only).
func (u *decompositionUseCase) OrderCompleted(ctx context.Context, evt domain.OrderCompletedEvent) error {
	return u.decompose(ctx, evt)
}

// TerminationRequested decomposes the delete items of a termination order the same way: the service
// order it queues has delete items, each naming the service item it takes down.
func (u *decompositionUseCase) TerminationRequested(ctx context.Context, evt domain.OrderCompletedEvent) error {
	return u.decompose(ctx, evt)
}

func (u *decompositionUseCase) decompose(ctx context.Context, evt domain.OrderCompletedEvent) error {
	if err := evt.Validate(); err != nil {
		return err
	}
	now := u.now()
	catalog, err := u.catalog.LoadCatalog(ctx)
	if err != nil {
		return err
	}
	d, err := domain.Decompose(evt, catalog, now)
	if err != nil {
		return err
	}
	var out *domain.OutboxEvent
	if len(d.ServiceOrder.Items) > 0 {
		out = serviceOrderCommand(d)
	}
	stored, err := u.repo.SaveDecomposition(ctx, d, out)
	if err != nil {
		return err
	}
	if len(d.UnmappedItems) > 0 {
		slog.Warn("order items without a decomposition rule", "orderId", d.OrderID, "items", d.UnmappedItems)
	}
	if !stored {
		slog.Info("order already decomposed", "orderId", d.OrderID)
	}
	return nil
}

// serviceOrderCommand is cmd.service.order.create: the decomposed TMF641 service order.
func serviceOrderCommand(d domain.Decomposition) *domain.OutboxEvent {
	// Marshalling plain strings and slices of them cannot fail.
	payload, _ := json.Marshal(d.ServiceOrder)
	return &domain.OutboxEvent{
		ID: uuid.NewString(), Topic: domain.TopicServiceOrderCreate, Payload: payload,
		Status: domain.OutboxStatusPending, CreatedAt: d.CreatedAt,
	}
}
