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
