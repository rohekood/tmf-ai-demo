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

// HandlePaymentRefunded handles evt.payment.refunded (docs/interfaces/account-payment.json), which
// Account Payment publishes when money was given back: an operator's refund of a bill payment, or the
// refund of a cancelled order. The event names the customer, which is how Billing names the billing
// account (customerId); the use case reads the account's payments and takes the allocation of every
// voided or refunded one off its bill, the same reconciliation a bill run or paymentAllocation does,
// so a reversal is noticed now instead of at the next run. Everything else in the event is ignored.
// The reconciliation is idempotent and serialised with a bill run by the account's lock, so a
// redelivery and a race with a run change nothing twice. An event that names no usable customer (or
// is not JSON) can never be processed and is dead-lettered; any other failure, Account Payment being
// unreachable included, is returned so the message is redelivered (and, after the retries,
// dead-lettered: the next bill run reverses it all the same).
func (e *Events) HandlePaymentRefunded(ctx context.Context, payload []byte) error {
	var in struct {
		CustomerID string `json:"customerId"`
	}
	if err := json.Unmarshal(payload, &in); err != nil {
		return rabbitmq.Permanent(err)
	}
	_, err := e.svc.AllocatePayments(ctx, in.CustomerID)
	if errors.Is(err, domain.ErrInvalidRequest) {
		return rabbitmq.Permanent(err)
	}
	return err
}
