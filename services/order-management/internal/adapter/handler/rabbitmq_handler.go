// Package handler adapts RabbitMQ commands to the order use cases.
package handler

import (
	"context"
	"encoding/json"
	"errors"

	"tmf/pkg/rabbitmq"
	"tmf/services/order-management/internal/core/domain"
	"tmf/services/order-management/internal/core/ports"
)

// OrderHandler consumes the commands Order Management serves.
type OrderHandler struct{ uc ports.OrderUseCase }

// NewOrderHandler wires the handler to its use case.
func NewOrderHandler(uc ports.OrderUseCase) *OrderHandler { return &OrderHandler{uc: uc} }

// HandleCreate handles cmd.order.management.create: the cart payload plus the sagaId. A payload
// that can never be processed is dead-lettered (rabbitmq.Permanent) instead of retried; any other
// failure is returned so the message is redelivered (the create is idempotent per sagaId).
func (h *OrderHandler) HandleCreate(ctx context.Context, payload []byte) error {
	var cmd struct {
		SagaID     string `json:"sagaId"`
		CartID     string `json:"cartId"`
		ID         string `json:"id"`
		CustomerID string `json:"customerId"`
	}
	if err := json.Unmarshal(payload, &cmd); err != nil {
		return rabbitmq.Permanent(err)
	}
	// POCV sends the cart as the shopping cart service serialises it (the cart's own id is "id")
	// plus the sagaId; docs/interfaces/order-management.json names it cartId, which wins.
	cartID := cmd.CartID
	if cartID == "" {
		cartID = cmd.ID
	}
	err := h.uc.CreateOrder(ctx, domain.CreateCommand{
		SagaID: cmd.SagaID, CartID: cartID, CustomerID: cmd.CustomerID, Cart: payload,
	})
	if errors.Is(err, domain.ErrInvalidCommand) {
		return rabbitmq.Permanent(err)
	}
	return err
}

// HandleCancel handles cmd.order.management.cancel {sagaId, orderId, reason}. A payload that can
// never be processed (not JSON, sagaId not a UUID) is dead-lettered like a create; any other
// failure is returned so the message is redelivered (the cancel is idempotent).
func (h *OrderHandler) HandleCancel(ctx context.Context, payload []byte) error {
	var cmd struct {
		SagaID  string `json:"sagaId"`
		OrderID string `json:"orderId"`
		Reason  string `json:"reason"`
	}
	if err := json.Unmarshal(payload, &cmd); err != nil {
		return rabbitmq.Permanent(err)
	}
	err := h.uc.CancelOrder(ctx, domain.CancelCommand{SagaID: cmd.SagaID, OrderID: cmd.OrderID, Reason: cmd.Reason})
	if errors.Is(err, domain.ErrInvalidCommand) {
		return rabbitmq.Permanent(err)
	}
	return err
}
