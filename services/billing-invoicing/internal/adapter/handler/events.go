package handler

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/billing-invoicing/internal/core/domain"
	"tmf/services/billing-invoicing/internal/core/ports"
)

// Events handles the events Billing consumes from the broker.
type Events struct{ svc ports.Invoicing }

// NewEvents returns the event handler over svc.
func NewEvents(svc ports.Invoicing) *Events { return &Events{svc: svc} }

// HandleTerminationRequested handles evt.order.management.termination.requested
// (docs/interfaces/order-management.json): the products of the delete items end, so their later
// charges are not billed. An event that can never be processed (not JSON, invalid) is
// dead-lettered (rabbitmq.Permanent); any other failure is returned so the message is redelivered
// (recording a termination is idempotent).
func (e *Events) HandleTerminationRequested(ctx context.Context, payload []byte) error {
	var in struct {
		OrderID         string          `json:"orderId"`
		CustomerID      string          `json:"customerId"`
		TerminationDate time.Time       `json:"terminationDate"`
		Items           json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(payload, &in); err != nil {
		return rabbitmq.Permanent(err)
	}
	err := e.svc.ProductsTerminated(ctx, domain.TerminationEvent{
		OrderID: in.OrderID, CustomerID: in.CustomerID, Date: in.TerminationDate, Items: in.Items,
	})
	if errors.Is(err, domain.ErrInvalidEvent) {
		return rabbitmq.Permanent(err)
	}
	return err
}

// HandleOrderCompleted handles evt.order.management.completed (docs/interfaces/order-management.json):
// it records which checkout saga paid for the order, the link from Rating's charges (which name the
// order) to Account Payment's checkout payment (which names the saga). Everything else in the event
// is ignored. An event that can never be recorded (not JSON, no saga, order or customer) is
// dead-lettered; any other failure is retried (recording is idempotent).
func (e *Events) HandleOrderCompleted(ctx context.Context, payload []byte) error {
	var in struct {
		SagaID     string `json:"sagaId"`
		OrderID    string `json:"orderId"`
		CustomerID string `json:"customerId"`
	}
	if err := json.Unmarshal(payload, &in); err != nil {
		return rabbitmq.Permanent(err)
	}
	err := e.svc.OrderCompleted(ctx, domain.OrderCompletedEvent{SagaID: in.SagaID, OrderID: in.OrderID, CustomerID: in.CustomerID})
	if errors.Is(err, domain.ErrInvalidEvent) {
		return rabbitmq.Permanent(err)
	}
	return err
}
