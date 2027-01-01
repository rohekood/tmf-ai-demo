package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"tmf/pkg/paymenttoken"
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
	case rabbitmq.EvtOrderManagementHeld:
		return h.HandleOrderHeld(ctx, payload)
	case rabbitmq.EvtOrderManagementReviewed:
		return h.HandleOrderReviewed(ctx, payload)
	}
	// q.pocv.saga is bound "#", so it also receives messages pocv sends or does not consume
	// (cmd.order.management.create / .cancel, cmd.payment.void, evt.payment.voided, ...). They
	// are acked and discarded; the Debug line makes that visible.
	slog.Debug("POCV: ignoring message with unhandled routing key", "routing_key", routingKey)
	return nil
}

// malformed marks an undecodable payload permanent: redelivery cannot fix it, so it is
// dead-lettered at once (and kept for an operator) instead of being retried or silently dropped.
func malformed(what string, err error) error {
	return rabbitmq.Permanent(fmt.Errorf("unmarshal %s: %w", what, err))
}

func (h *RabbitMQHandler) HandleSubmitOrder(ctx context.Context, payload []byte) error {
	var cmd domain.SubmitOrderCommand
	if err := json.Unmarshal(payload, &cmd); err != nil {
		slog.Error("POCV: error unmarshaling order command", "error", err)
		return rabbitmq.Permanent(fmt.Errorf("unmarshal order command: %w", err)) // dead-letter, never retry
	}

	if cmd.SagaID != "" {
		if _, err := uuid.Parse(cmd.SagaID); err != nil {
			slog.Warn("POCV: dead-lettering order command with malformed sagaId", "saga_id", cmd.SagaID, "error", err)
			return rabbitmq.Permanent(fmt.Errorf("malformed sagaId %q: %w", cmd.SagaID, err))
		}
	}

	// A token that is present must be a provider token's shape: anything else (a card number, free
	// text, a placeholder) is refused here and dead-lettered, never replaced by a fallback and never
	// logged. An absent one is for the saga to judge: a free cart needs none, any other cannot be paid.
	if cmd.PaymentMethodToken != "" {
		if err := paymenttoken.Validate(cmd.PaymentMethodToken); err != nil {
			slog.Warn("POCV: dead-lettering order command with an invalid payment method token", "cart_id", cmd.CartID, "saga_id", cmd.SagaID, "reason", err.Error(), "payment_method", paymenttoken.Mask(cmd.PaymentMethodToken))
			return rabbitmq.Permanent(fmt.Errorf("invalid payment method token: %w", err))
		}
	}

	// Start Saga. A checkout whose credit pre-check was referred starts with its order held.
	var err error
	if cmd.CreditReferral != nil {
		err = h.useCase.StartReferredSaga(ctx, cmd.CartID, cmd.SagaID, cmd.PaymentMethodToken, *cmd.CreditReferral)
	} else {
		err = h.useCase.StartSaga(ctx, cmd.CartID, cmd.SagaID, cmd.PaymentMethodToken)
	}
	if err != nil {
		slog.Error("POCV: error starting saga", "error", err)
		return err // Retry
	}

	slog.Info("POCV: saga started", "cart_id", cmd.CartID, "credit_referral", cmd.CreditReferral != nil, "payment_method", paymenttoken.Mask(cmd.PaymentMethodToken))
	return nil
}

func (h *RabbitMQHandler) HandleInventoryReserved(ctx context.Context, payload []byte) error {
	type InventoryReservedEvent struct {
		OrderID string `json:"orderId"` // Assuming OrderID maps to SagaID
	}
	var evt InventoryReservedEvent
	if err := json.Unmarshal(payload, &evt); err != nil {
		slog.Error("POCV: error unmarshaling inventory event", "error", err)
		return malformed("inventory reserved event", err)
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
		return malformed("inventory failed event", err)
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
		return malformed("payment authorized event", err)
	}

	if err := h.useCase.HandlePaymentAuthorized(ctx, evt.SagaID); err != nil {
		return err
	}
	return nil
}

func (h *RabbitMQHandler) HandlePaymentDeclined(ctx context.Context, payload []byte) error {
	type PaymentDeclinedEvent struct {
		SagaID string `json:"sagaId"`
		Reason string `json:"reason"`
	}
	var evt PaymentDeclinedEvent
	if err := json.Unmarshal(payload, &evt); err != nil {
		return malformed("payment declined event", err)
	}

	if err := h.useCase.HandlePaymentDeclined(ctx, evt.SagaID, evt.Reason); err != nil {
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
		return malformed("inventory released event", err)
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
		return malformed("order created event", err)
	}
	if evt.SagaID == "" {
		slog.Warn("POCV: dead-lettering order created event without a sagaId")
		return rabbitmq.Permanent(errors.New("order created event has no sagaId"))
	}
	if _, err := uuid.Parse(evt.OrderID); err != nil {
		slog.Warn("POCV: dead-lettering order created event with malformed orderId", "saga_id", evt.SagaID, "order_id", evt.OrderID, "error", err)
		return rabbitmq.Permanent(fmt.Errorf("malformed orderId %q: %w", evt.OrderID, err))
	}

	if err := h.useCase.HandleOrderCreated(ctx, evt.SagaID, evt.OrderID); err != nil {
		return err
	}
	return nil
}

// HandleOrderHeld handles evt.order.management.held {sagaId, orderId, customerId, reasons} (pocv reads only sagaId and orderId): Order Management
// stored the order of a referred checkout held. A reply that can never be matched to a saga (no
// sagaId, an orderId that is no UUID) is dead-lettered, like a created reply.
func (h *RabbitMQHandler) HandleOrderHeld(ctx context.Context, payload []byte) error {
	var evt struct {
		SagaID  string `json:"sagaId"`
		OrderID string `json:"orderId"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil {
		return malformed("order held event", err)
	}
	if err := requireSagaAndOrder("order held event", evt.SagaID, evt.OrderID); err != nil {
		return err
	}
	return h.useCase.HandleOrderHeld(ctx, evt.SagaID, evt.OrderID)
}

// HandleOrderReviewed handles evt.order.management.reviewed {sagaId, orderId, customerId, decision, result,
// reason?} (pocv ignores customerId): the answer to the operator's decision on a held order.
func (h *RabbitMQHandler) HandleOrderReviewed(ctx context.Context, payload []byte) error {
	var evt struct {
		SagaID   string `json:"sagaId"`
		OrderID  string `json:"orderId"`
		Decision string `json:"decision"`
		Result   string `json:"result"`
		Reason   string `json:"reason"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil {
		return malformed("order reviewed event", err)
	}
	if err := requireSagaAndOrder("order reviewed event", evt.SagaID, evt.OrderID); err != nil {
		return err
	}
	return h.useCase.HandleOrderReviewed(ctx, evt.SagaID, evt.OrderID, evt.Decision, evt.Result, evt.Reason)
}

// requireSagaAndOrder dead-letters (rabbitmq.Permanent) an event without a sagaId or with an
// orderId that is no UUID: redelivery cannot fix it and no saga can be matched.
func requireSagaAndOrder(what, sagaID, orderID string) error {
	if sagaID == "" {
		slog.Warn("POCV: dead-lettering " + what + " without a sagaId")
		return rabbitmq.Permanent(fmt.Errorf("%s has no sagaId", what))
	}
	if _, err := uuid.Parse(orderID); err != nil {
		slog.Warn("POCV: dead-lettering "+what+" with malformed orderId", "saga_id", sagaID, "order_id", orderID, "error", err)
		return rabbitmq.Permanent(fmt.Errorf("malformed orderId %q: %w", orderID, err))
	}
	return nil
}

// HandleQuoteAccepted handles evt.quote.accepted (docs/interfaces/quote.json) from
// q.pocv.quote.accepted: it starts the checkout saga from the quote's snapshot, under the quote
// id (idempotent: the quote service's outbox is at-least-once). An event that can never start an
// order is dead-lettered (rabbitmq.Permanent) for an operator: not JSON, a quoteId that is no UUID,
// no cartId, no customerId (it cannot be credit-checked), no items, or a gross total that is negative. A start that fails is returned, so the
// message is redelivered.
func (h *RabbitMQHandler) HandleQuoteAccepted(ctx context.Context, payload []byte) error {
	var q domain.AcceptedQuote
	if err := json.Unmarshal(payload, &q); err != nil {
		slog.Error("POCV: error unmarshaling quote accepted event", "error", err)
		return malformed("quote accepted event", err)
	}
	if _, err := uuid.Parse(q.QuoteID); err != nil {
		slog.Warn("POCV: dead-lettering quote accepted event with malformed quoteId", "quote_id", q.QuoteID, "error", err)
		return rabbitmq.Permanent(fmt.Errorf("malformed quoteId %q: %w", q.QuoteID, err))
	}
	if q.CartID == "" || strings.TrimSpace(q.CustomerID) == "" || len(q.Items) == 0 || q.Totals.Gross < 0 {
		slog.Warn("POCV: dead-lettering quote accepted event that cannot start an order", "quote_id", q.QuoteID)
		return rabbitmq.Permanent(errors.New("quote accepted event needs a cartId, a customerId (the credit check scores it), items and a non-negative gross total"))
	}

	res, err := h.useCase.StartSagaFromQuote(ctx, q)
	if err != nil {
		slog.Error("POCV: error starting saga from quote", "quote_id", q.QuoteID, "error", err)
		return err // Retry
	}
	switch res.Outcome {
	case domain.QuoteHandoverStarted:
		slog.Info("POCV: saga started from quote", "quote_id", q.QuoteID, "cart_id", q.CartID)
	case domain.QuoteHandoverFolded:
		slog.Info("POCV: quote folded into the cart's running saga", "quote_id", q.QuoteID, "cart_id", q.CartID)
	case domain.QuoteHandoverRejected:
		slog.Warn("POCV: quote handover refused; no order started", "quote_id", q.QuoteID, "cart_id", q.CartID, "reason", res.Reason)
	default:
		slog.Info("POCV: quote handover already handled", "quote_id", q.QuoteID, "cart_id", q.CartID)
	}
	return nil
}
