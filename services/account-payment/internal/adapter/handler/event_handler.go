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

// The routing keys of the events Customer Management publishes on customer.events, which the
// service consumes. It publishes evt.customer.created, updated (full entity, also on a status
// change) and deleted ({"id"}); it declares evt.customer.stateChange but publishes none today, the
// service consumes it for the day it does (same entity as the body).
const (
	CustomerCreatedEvent     = "evt.customer.created"
	CustomerUpdatedEvent     = "evt.customer.updated"
	CustomerStateChangeEvent = "evt.customer.stateChange"
	CustomerDeletedEvent     = "evt.customer.deleted"
)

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

// HandleCustomerChanged handles evt.customer.updated and evt.customer.stateChange: the customer
// entity, of which id, name and status are read. The customer's account follows it
// (ports.UseCase.SyncCustomer): a derived account name is renamed, the state follows the status
// (Active, Suspended, Closed). A customer without an account is not an error. A body that is not
// JSON, a field that is not text, a blank id or an unknown status is dead-lettered; a storage
// failure is returned so the message is redelivered.
func (h *EventHandler) HandleCustomerChanged(ctx context.Context, payload []byte) error {
	var evt struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	changed, err := h.uc.SyncCustomer(ctx, evt.ID, evt.Name, evt.Status)
	if err := classify(err); err != nil {
		return err
	}
	slog.InfoContext(ctx, "customer changed event handled", "customerId", evt.ID, "status", evt.Status, "accountChanged", changed)
	return nil
}

// HandleCustomerDeleted handles evt.customer.deleted ({"id": "<customer id>"}): the customer's
// account is closed, never deleted (payments reference it). A customer without an account, or one
// already closed, is not an error. Malformed bodies are dead-lettered like HandleCustomerChanged.
func (h *EventHandler) HandleCustomerDeleted(ctx context.Context, payload []byte) error {
	var evt struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	closed, err := h.uc.CloseCustomerAccount(ctx, evt.ID)
	if err := classify(err); err != nil {
		return err
	}
	slog.InfoContext(ctx, "customer deleted event handled", "customerId", evt.ID, "accountClosed", closed)
	return nil
}

// classify dead-letters what can never succeed (domain.ErrInvalid) and passes storage failures
// through so the message is retried.
func classify(err error) error {
	if errors.Is(err, domain.ErrInvalid) {
		return rabbitmq.Permanent(err)
	}
	return err
}
