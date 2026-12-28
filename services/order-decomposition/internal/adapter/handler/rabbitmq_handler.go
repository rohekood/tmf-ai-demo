// Package handler adapts RabbitMQ events to the decomposition use case.
package handler

import (
	"context"
	"encoding/json"
	"errors"

	"tmf/pkg/rabbitmq"
	"tmf/services/order-decomposition/internal/core/domain"
	"tmf/services/order-decomposition/internal/core/ports"
)

// EventHandler consumes the events Order Decomposition reacts to.
type EventHandler struct{ uc ports.DecompositionUseCase }

// NewEventHandler wires the handler to its use case.
func NewEventHandler(uc ports.DecompositionUseCase) *EventHandler { return &EventHandler{uc: uc} }

// HandleOrderCompleted handles evt.order.management.completed (docs/interfaces/order-management.json):
// the order with its customer and items. An event that can never be processed (not JSON, an orderId
// that is not a UUID, items that are not a list) is dead-lettered (rabbitmq.Permanent) instead of
// retried; any other failure is returned so the message is redelivered (the decomposition is
// idempotent per order).
func (h *EventHandler) HandleOrderCompleted(ctx context.Context, payload []byte) error {
	return h.handle(ctx, payload, h.uc.OrderCompleted)
}

// HandleTerminationRequested handles evt.order.management.termination.requested
// (docs/interfaces/order-management.json): the same envelope as the completed event, its items having
// action delete. Failures are classified as for HandleOrderCompleted.
func (h *EventHandler) HandleTerminationRequested(ctx context.Context, payload []byte) error {
	return h.handle(ctx, payload, h.uc.TerminationRequested)
}

func (h *EventHandler) handle(ctx context.Context, payload []byte, apply func(context.Context, domain.OrderCompletedEvent) error) error {
	var evt struct {
		SagaID     string          `json:"sagaId"`
		OrderID    string          `json:"orderId"`
		CustomerID string          `json:"customerId"`
		Items      json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	err := apply(ctx, domain.OrderCompletedEvent{
		SagaID: evt.SagaID, OrderID: evt.OrderID, CustomerID: evt.CustomerID, Items: evt.Items,
	})
	if errors.Is(err, domain.ErrInvalidEvent) {
		return rabbitmq.Permanent(err)
	}
	return err
}
