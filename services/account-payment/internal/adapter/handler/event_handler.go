package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"tmf/pkg/rabbitmq"
	"tmf/services/account-payment/internal/core/domain"
	"tmf/services/account-payment/internal/core/ports"
)

// CustomerCreatedEvent is the routing key of the event Customer Management publishes on customer.events
// when a customer is created.
const CustomerCreatedEvent = "evt.customer.created"

// EventHandler consumes the events Account Payment reacts to.
type EventHandler struct{ uc ports.UseCase }

// NewEventHandler wires the handler to its use case.
func NewEventHandler(uc ports.UseCase) *EventHandler { return &EventHandler{uc: uc} }

// HandleCustomerCreated handles evt.customer.created (docs/interfaces/account-payment.json): the
// customer entity Customer Management publishes through its outbox. Only the customer's id and
// display name are read. The customer gets its billing account unless it already has one, so a
// redelivery, or the race with POST billingAccount, creates nothing twice. An event that can never
// be processed (not JSON, an id or name that is not text, no usable id) is dead-lettered
// (rabbitmq.Permanent) instead of retried; a storage failure is returned so the message is
// redelivered.
func (h *EventHandler) HandleCustomerCreated(ctx context.Context, payload []byte) error {
	var evt struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	created, err := h.uc.EnsureAccount(ctx, evt.ID, evt.Name)
	if errors.Is(err, domain.ErrInvalid) {
		return rabbitmq.Permanent(err)
	}
	if err != nil {
		return err
	}
	slog.InfoContext(ctx, "customer created event handled", "customerId", evt.ID, "accountCreated", created)
	return nil
}
