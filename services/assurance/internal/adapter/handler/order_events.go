package handler

import (
	"context"
	"encoding/json"
	"errors"

	"tmf/pkg/rabbitmq"
	"tmf/services/assurance/internal/core/domain"
	"tmf/services/assurance/internal/core/ports"
)

// OrderEvents handles the order events of the B2B order level SLA clock
// (services/assurance/docs/ARCHITECTURE.md s.9), consumed from q.assurance.order.sla.
type OrderEvents struct{ svc ports.OrderSLA }

// NewOrderEvents returns the order event handlers over svc.
func NewOrderEvents(svc ports.OrderSLA) *OrderEvents { return &OrderEvents{svc: svc} }

// permanent dead-letters what can never be processed (an invalid event, a customer that cannot be
// classified); any other failure is returned so the message is retried.
func permanent(err error) error {
	if errors.Is(err, domain.ErrInvalidRequest) || errors.Is(err, domain.ErrUnclassifiedCustomer) {
		return rabbitmq.Permanent(err)
	}
	return err
}

// HandleOrderCreated handles evt.order.management.created (docs/interfaces/order-management.json):
// the order is placed, so the clock of a B2B order starts. A payload that is not JSON or has no
// canonical orderId, and a customer that is unknown or of no known party type, are dead-lettered.
func (e *OrderEvents) HandleOrderCreated(ctx context.Context, payload []byte) error {
	var evt struct {
		OrderID    string `json:"orderId"`
		SagaID     string `json:"sagaId"`
		CustomerID string `json:"customerId"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	_, err := e.svc.StartOrderClock(ctx, domain.PlacedOrder{OrderID: evt.OrderID, SagaID: evt.SagaID, CustomerID: evt.CustomerID})
	return permanent(err)
}

// HandleOrderReviewed handles evt.order.management.reviewed (docs/interfaces/order-management.json):
// the credit review of a held order approved it (result applied or already_applied), which
// releases the order without a created event, so the clock of a B2B order starts now. A rejection,
// a conflict and an order without a customer start nothing. The payload carries the customerId.
func (e *OrderEvents) HandleOrderReviewed(ctx context.Context, payload []byte) error {
	var evt struct {
		OrderID    string `json:"orderId"`
		SagaID     string `json:"sagaId"`
		CustomerID string `json:"customerId"`
		Decision   string `json:"decision"`
		Result     string `json:"result"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	released := evt.Decision == domain.ReviewApproved && (evt.Result == domain.ReviewApplied || evt.Result == domain.ReviewAlreadyApplied)
	if !released {
		return nil
	}
	_, err := e.svc.StartOrderClock(ctx, domain.PlacedOrder{OrderID: evt.OrderID, SagaID: evt.SagaID, CustomerID: evt.CustomerID})
	return permanent(err)
}

// HandleFulfilmentChanged handles evt.order.management.fulfilment.changed: the service order of the
// product order completed (fulfilment complete) or was cancelled, which ends the clock. Every other
// state (a failed service order is fallout, worked as a ticket, and the order is still unfulfilled)
// leaves it running.
func (e *OrderEvents) HandleFulfilmentChanged(ctx context.Context, payload []byte) error {
	var evt struct {
		OrderID         string `json:"orderId"`
		FulfilmentState string `json:"fulfilmentState"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	var end string
	switch evt.FulfilmentState {
	case domain.FulfilmentCompleted:
		end = domain.OrderSLAFulfilled
	case domain.FulfilmentCancelled:
		end = domain.OrderSLACancelled
	default:
		return nil
	}
	_, err := e.svc.EndOrderClock(ctx, evt.OrderID, end)
	return permanent(err)
}

// HandleOrderCancelled handles evt.order.management.cancelled: result cancelled or already_cancelled
// ends the clock; not_found (and any other result) does not.
func (e *OrderEvents) HandleOrderCancelled(ctx context.Context, payload []byte) error {
	var evt struct {
		OrderID string `json:"orderId"`
		Result  string `json:"result"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	if evt.Result != domain.CancelResultCancelled && evt.Result != domain.CancelResultAlreadyCancelled {
		return nil
	}
	_, err := e.svc.EndOrderClock(ctx, evt.OrderID, domain.OrderSLACancelled)
	return permanent(err)
}
