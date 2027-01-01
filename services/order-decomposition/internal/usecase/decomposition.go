// Package usecase implements the Order Decomposition use case.
package usecase

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"tmf/pkg/erasure"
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
	// The form the erase, the ledger and the audit redaction match (PERSONAL_DATA.md s.4.13).
	evt.CustomerID = erasure.CanonicalCustomerID(evt.CustomerID)
	now := u.now()
	catalog, err := u.catalog.LoadCatalog(ctx)
	if err != nil {
		return err
	}
	d, err := domain.Decompose(evt, catalog, now)
	if err != nil {
		return err
	}
	stored, err := u.repo.SaveDecomposition(ctx, d, outboxEvent)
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

// outboxEvent is the event queued with the decomposition as stored: the service-order command, or
// the completed state change of an order with no service item.
func outboxEvent(d domain.Decomposition) *domain.OutboxEvent {
	if len(d.ServiceOrder.Items) == 0 {
		return nothingToFulfilEvent(d)
	}
	return serviceOrderCommand(d)
}

// nothingToFulfilEvent is evt.service.order.state.changed for an order with no service item: a
// completed service order that was never created, with the id of the decomposition, no items and
// nothingToFulfil. Service Inventory creates no service from it (no add item), Assurance acts on failed
// ones only, and Order Management records it as the fulfilment of the product order.
func nothingToFulfilEvent(d domain.Decomposition) *domain.OutboxEvent {
	type serviceOrder struct {
		ID               string            `json:"id"`
		ExternalID       string            `json:"externalId"`
		OrderID          string            `json:"orderId"`
		SagaID           string            `json:"sagaId,omitempty"`
		CustomerID       string            `json:"customerId,omitempty"`
		State            string            `json:"state"`
		NothingToFulfil  bool              `json:"nothingToFulfil"`
		OrderDate        time.Time         `json:"orderDate"`
		CompletionDate   time.Time         `json:"completionDate"`
		ServiceOrderItem []json.RawMessage `json:"serviceOrderItem"`
	}
	// Strings, times and an empty slice: marshalling cannot fail.
	payload, _ := json.Marshal(struct {
		ServiceOrder serviceOrder `json:"serviceOrder"`
	}{serviceOrder{
		ID: d.ID, ExternalID: d.OrderID, OrderID: d.OrderID, SagaID: d.SagaID, CustomerID: d.CustomerID,
		State: "completed", NothingToFulfil: true, OrderDate: d.CreatedAt, CompletionDate: d.CreatedAt,
		ServiceOrderItem: []json.RawMessage{},
	}})
	return &domain.OutboxEvent{
		ID: uuid.NewString(), Topic: domain.TopicServiceOrderStateChanged, Payload: payload,
		Status: domain.OutboxStatusPending, CreatedAt: d.CreatedAt,
	}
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
