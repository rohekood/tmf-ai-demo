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

// HandleSagaStatusChanged handles evt.order.saga.status.changed (docs/interfaces/saga.json): only
// COMPLETED matters. An event that can never be processed (not JSON, a COMPLETED event without a
// valid orderId, an order that does not exist, items that are not a list) is dead-lettered
// (rabbitmq.Permanent) instead of retried; any other failure is returned so the message is
// redelivered (the creation is idempotent per order item).
func (h *EventHandler) HandleSagaStatusChanged(ctx context.Context, payload []byte) error {
	var evt struct {
		SagaID  string `json:"sagaId"`
		OrderID string `json:"orderId"`
		Status  string `json:"status"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	err := h.uc.OrderCompleted(ctx, domain.OrderCompletedEvent{SagaID: evt.SagaID, OrderID: evt.OrderID, Status: evt.Status})
	if errors.Is(err, domain.ErrInvalidEvent) || errors.Is(err, domain.ErrOrderNotFound) {
		return rabbitmq.Permanent(err)
	}
	return err
}
