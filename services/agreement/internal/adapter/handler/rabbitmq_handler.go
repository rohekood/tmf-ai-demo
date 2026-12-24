// Package handler adapts RabbitMQ events and the TMF651 REST API to the agreement use cases.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"tmf/pkg/rabbitmq"
	"tmf/services/agreement/internal/core/domain"
	"tmf/services/agreement/internal/core/ports"
)

// EventHandler consumes the events Agreement Management reacts to.
type EventHandler struct{ uc ports.AgreementUseCase }

// NewEventHandler wires the handler to its use case.
func NewEventHandler(uc ports.AgreementUseCase) *EventHandler { return &EventHandler{uc: uc} }

// HandleOrderCompleted handles evt.order.management.completed (docs/interfaces/order-management.json):
// the order with its customer and items. An event that can never be processed (not JSON, an orderId
// that is not a UUID, items that are not a list) is dead-lettered (rabbitmq.Permanent) instead of
// retried; any other failure is returned so the message is redelivered (the creation is idempotent
// per order).
func (h *EventHandler) HandleOrderCompleted(ctx context.Context, payload []byte) error {
	var evt struct {
		SagaID     string          `json:"sagaId"`
		OrderID    string          `json:"orderId"`
		CustomerID string          `json:"customerId"`
		Items      json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	err := h.uc.OrderCompleted(ctx, domain.OrderCompletedEvent{
		SagaID: evt.SagaID, OrderID: evt.OrderID, CustomerID: evt.CustomerID, Items: evt.Items,
	})
	if errors.Is(err, domain.ErrInvalidEvent) {
		return rabbitmq.Permanent(err)
	}
	if err == nil && evt.CustomerID == "" {
		// Warned only once the event has been accepted, never for one that is dead-lettered or
		// retried. Still accepted (defence in depth, as Product Inventory does): the agreement stays
		// reachable by orderId, but it has no engagedParty, so its customer cannot find or sign it.
		slog.WarnContext(ctx, "order completed without a customerId: agreement created without an engaged party",
			"orderId", evt.OrderID, "sagaId", evt.SagaID)
	}
	return err
}
