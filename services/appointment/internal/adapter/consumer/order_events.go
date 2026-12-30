// Package consumer handles the events Appointment Management consumes from RabbitMQ.
package consumer

import (
	"context"
	"encoding/json"
	"log/slog"

	"tmf/pkg/rabbitmq"
	"tmf/services/appointment/internal/core/domain"
	"tmf/services/appointment/internal/core/ports"
)

const (
	// EvtOrderManagementCancelled is the event of Order Management (exchange ex.domain.order) that
	// a product order was cancelled; the service consumes it from q.appointment.order.cancel
	// (scripts/rabbitmq/definitions.json).
	EvtOrderManagementCancelled = "evt.order.management.cancelled"

	// resultCancelled and resultAlreadyCancelled are the results that name a cancelled product
	// order; not_found names no order (docs/interfaces/order-management.json).
	resultCancelled        = "cancelled"
	resultAlreadyCancelled = "already_cancelled"
)

// OrderEvents handles the events of Order Management.
type OrderEvents struct{ svc ports.OrderCancellation }

// NewOrderEvents returns the handlers over the use case.
func NewOrderEvents(svc ports.OrderCancellation) *OrderEvents { return &OrderEvents{svc: svc} }

// orderCancelled is the part of evt.order.management.cancelled this service reads; customerId and
// sagaId are not needed.
type orderCancelled struct {
	OrderID string `json:"orderId"`
	Result  string `json:"result"`
}

// HandleOrderCancelled handles evt.order.management.cancelled: when the product order is cancelled
// (result cancelled or already_cancelled) the technician slot booked for it is released, that is
// its live appointments are cancelled (CancelForOrder, idempotent, so a redelivery or the
// already_cancelled of a repeated cancel is harmless). not_found names no order and is ignored.
// A payload that is not JSON, or says cancelled without naming the order, can never be processed
// and is dead-lettered; any other failure is returned, so the event is retried.
func (e *OrderEvents) HandleOrderCancelled(ctx context.Context, payload []byte) error {
	var in orderCancelled
	if err := json.Unmarshal(payload, &in); err != nil {
		return rabbitmq.Permanent(err)
	}
	if in.Result != resultCancelled && in.Result != resultAlreadyCancelled {
		slog.DebugContext(ctx, "product order cancel event without a cancelled product order, ignored", "orderId", in.OrderID, "result", in.Result)
		return nil
	}
	err := e.svc.CancelForOrder(ctx, in.OrderID)
	if domain.IsValidation(err) {
		return rabbitmq.Permanent(err)
	}
	return err
}
