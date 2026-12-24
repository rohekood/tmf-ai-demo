// Package handler adapts RabbitMQ events and the TMF637 REST API to the product use cases.
package handler

import (
	"context"
	"encoding/json"
	"errors"

	"tmf/pkg/rabbitmq"
	"tmf/services/product-inventory/internal/core/domain"
	"tmf/services/product-inventory/internal/core/ports"
)

// EventHandler consumes the events Product Inventory reacts to.
type EventHandler struct{ uc ports.ProductUseCase }

// NewEventHandler wires the handler to its use case.
func NewEventHandler(uc ports.ProductUseCase) *EventHandler { return &EventHandler{uc: uc} }

// HandleOrderCompleted handles evt.order.management.completed (docs/interfaces/order-management.json):
// the order with its customer and items. An event that can never be processed (not JSON, an orderId
// that is not a UUID, items that are not a list) is dead-lettered (rabbitmq.Permanent) instead of
// retried; any other failure is returned so the message is redelivered (the creation is idempotent
// per order item).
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
	return err
}
