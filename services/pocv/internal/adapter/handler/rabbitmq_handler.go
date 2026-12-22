package handler

import (
	"context"
	"encoding/json"
	"log/slog"

	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/core/domain"
	"tmf/services/pocv/internal/core/ports"

	"github.com/google/uuid"
)

type RabbitMQHandler struct {
	useCase   ports.SagaUseCase
	publisher rabbitmq.Publisher
}

func NewRabbitMQHandler(uc ports.SagaUseCase, pub rabbitmq.Publisher) *RabbitMQHandler {
	return &RabbitMQHandler{useCase: uc, publisher: pub}
}

// Dispatcher
func (h *RabbitMQHandler) HandleSagaEvent(ctx context.Context, payload []byte) error {
	routingKey, _ := ctx.Value(rabbitmq.ContextKeyRoutingKey).(string)

	switch routingKey {
	case rabbitmq.CmdOrderCheckoutSubmit:
		return h.HandleSubmitOrder(ctx, payload)
	case rabbitmq.EvtInventoryResourceReserved:
		return h.HandleInventoryReserved(ctx, payload)
	case rabbitmq.EvtInventoryResourceFailed:
		return h.HandleInventoryFailed(ctx, payload)
	case rabbitmq.EvtPaymentTransactionAuthorized:
		return h.HandlePaymentAuthorized(ctx, payload)
	case rabbitmq.EvtPaymentTransactionDeclined:
		return h.HandlePaymentDeclined(ctx, payload)
	case rabbitmq.EvtInventoryResourceReleased:
		return h.HandleInventoryReleased(ctx, payload)
	case rabbitmq.EvtOrderManagementCreated:
		return h.HandleOrderCreated(ctx, payload)
	}
	// q.pocv.saga is bound "#", so it also receives messages pocv sends or does not consume
	// (cmd.order.management.create / .cancel, cmd.payment.void, evt.payment.voided, ...). They
	// are acked and discarded; the Debug line makes that visible.
	slog.Debug("POCV: ignoring message with unhandled routing key", "routing_key", routingKey)
	return nil
}

func (h *RabbitMQHandler) HandleSubmitOrder(ctx context.Context, payload []byte) error {
	var cmd domain.SubmitOrderCommand
	if err := json.Unmarshal(payload, &cmd); err != nil {
		slog.Error("POCV: error unmarshaling order command", "error", err)
		return nil // Don't retry malformed
	}

	if cmd.SagaID != "" {
		if _, err := uuid.Parse(cmd.SagaID); err != nil {
			slog.Warn("POCV: dropping order command with malformed sagaId", "saga_id", cmd.SagaID, "error", err)
			return nil // Don't retry malformed
		}
	}

	// Start Saga
	if err := h.useCase.StartSaga(ctx, cmd.CartID, cmd.SagaID); err != nil {
		slog.Error("POCV: error starting saga", "error", err)
		return err // Retry
	}

	slog.Info("POCV: saga started", "cart_id", cmd.CartID)
	return nil
}

func (h *RabbitMQHandler) HandleInventoryReserved(ctx context.Context, payload []byte) error {
	type InventoryReservedEvent struct {
		OrderID string `json:"orderId"` // Assuming OrderID maps to SagaID
	}
	var evt InventoryReservedEvent
	if err := json.Unmarshal(payload, &evt); err != nil {
		slog.Error("POCV: error unmarshaling inventory event", "error", err)
		return nil
	}

	if err := h.useCase.HandleInventoryReserved(ctx, evt.OrderID); err != nil {
		slog.Error("POCV: error processing inventory reserved", "error", err)
		return err
	}

	slog.Info("POCV: inventory processed", "saga_id", evt.OrderID)
	return nil
}

func (h *RabbitMQHandler) HandleInventoryFailed(ctx context.Context, payload []byte) error {
	type InventoryFailedEvent struct {
		OrderID string `json:"orderId"`
		Reason  string `json:"reason"`
	}
	var evt InventoryFailedEvent
	if err := json.Unmarshal(payload, &evt); err != nil {
		return nil
	}

	if err := h.useCase.HandleInventoryFailed(ctx, evt.OrderID); err != nil {
		return err
	}
	return nil
}

func (h *RabbitMQHandler) HandlePaymentAuthorized(ctx context.Context, payload []byte) error {
	type PaymentAuthorizedEvent struct {
		SagaID string `json:"sagaId"`
	}
	var evt PaymentAuthorizedEvent
	if err := json.Unmarshal(payload, &evt); err != nil {
		return nil
	}

	if err := h.useCase.HandlePaymentAuthorized(ctx, evt.SagaID); err != nil {
		return err
	}
	return nil
}

func (h *RabbitMQHandler) HandlePaymentDeclined(ctx context.Context, payload []byte) error {
	type PaymentDeclinedEvent struct {
		SagaID string `json:"sagaId"`
	}
	var evt PaymentDeclinedEvent
	if err := json.Unmarshal(payload, &evt); err != nil {
		return nil
	}

	if err := h.useCase.HandlePaymentDeclined(ctx, evt.SagaID); err != nil {
		return err
	}
	return nil
}

func (h *RabbitMQHandler) HandleInventoryReleased(ctx context.Context, payload []byte) error {
	type InventoryReleasedEvent struct {
		SagaID string `json:"sagaId"`
	}
	var evt InventoryReleasedEvent
	if err := json.Unmarshal(payload, &evt); err != nil {
		return nil
	}

	return h.useCase.HandleInventoryReleased(ctx, evt.SagaID)
}

func (h *RabbitMQHandler) HandleOrderCreated(ctx context.Context, payload []byte) error {
	// Order Management echoes the saga id of cmd.order.management.create and adds
	// the id of the order it created.
	type OrderCreatedEvent struct {
		SagaID  string `json:"sagaId"`
		OrderID string `json:"orderId"`
	}
	var evt OrderCreatedEvent
	if err := json.Unmarshal(payload, &evt); err != nil {
		return nil
	}
	if evt.SagaID == "" {
		slog.Warn("POCV: dropping order created event without a sagaId")
		return nil // Don't retry malformed
	}
	if _, err := uuid.Parse(evt.OrderID); err != nil {
		slog.Warn("POCV: dropping order created event with malformed orderId", "saga_id", evt.SagaID, "order_id", evt.OrderID, "error", err)
		return nil // Don't retry malformed
	}

	if err := h.useCase.HandleOrderCreated(ctx, evt.SagaID, evt.OrderID); err != nil {
		return err
	}
	return nil
}
