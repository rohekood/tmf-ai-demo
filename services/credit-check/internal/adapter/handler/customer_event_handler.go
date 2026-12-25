package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/credit-check/internal/core/domain"
	"tmf/services/credit-check/internal/core/ports"
)

// The customer events Credit Check learns the start of a customer's tenure from, published by
// Customer Management on customer.events.
const (
	CustomerCreatedEvent = "evt.customer.created"
	CustomerUpdatedEvent = "evt.customer.updated"
)

// CustomerEventHandler consumes the customer events.
type CustomerEventHandler struct {
	uc     ports.CustomerEventUseCase
	logger *slog.Logger
}

// NewCustomerEventHandler wires the handler to its use case.
func NewCustomerEventHandler(uc ports.CustomerEventUseCase, logger *slog.Logger) *CustomerEventHandler {
	return &CustomerEventHandler{uc: uc, logger: logger}
}

// HandleCustomer handles evt.customer.created and evt.customer.updated: the customer entity
// Customer Management publishes (docs/interfaces/customer-management.json). Only the id and the
// start date are read: validForStart, or createdAt when that is absent or the zero time. The
// customer's tenure counts from the earliest date seen, so redeliveries, reordering and an update
// after the operator seeded an earlier date change nothing. An event that can never be applied
// (not JSON, ids or dates of the wrong type or format, no id) is dead-lettered
// (rabbitmq.Permanent); an event without any start date has nothing to learn and is skipped; a
// storage failure is returned so the message is redelivered.
func (h *CustomerEventHandler) HandleCustomer(ctx context.Context, payload []byte) error {
	var evt struct {
		ID            string `json:"id"`
		ValidForStart string `json:"validForStart"`
		CreatedAt     string `json:"createdAt"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	since, err := startDate(evt.ValidForStart, evt.CreatedAt)
	if err != nil {
		return rabbitmq.Permanent(err)
	}
	if since.IsZero() && evt.ID != "" {
		h.logger.DebugContext(ctx, "customer event has no start date, skipped", "customerId", evt.ID)
		return nil
	}
	err = h.uc.RecordCustomerSince(ctx, evt.ID, since)
	if errors.Is(err, domain.ErrInvalidCustomerEvent) {
		return rabbitmq.Permanent(err)
	}
	if err != nil {
		return err
	}
	h.logger.InfoContext(ctx, "customer since recorded", "customerId", evt.ID, "since", since)
	return nil
}

// startDate is validForStart, or createdAt when that is empty or the zero time; the zero time
// means the event has no date.
func startDate(validForStart, createdAt string) (time.Time, error) {
	for _, raw := range []string{validForStart, createdAt} {
		if raw == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return time.Time{}, fmt.Errorf("customer event date %q: %w", raw, err)
		}
		if !t.IsZero() {
			return t, nil
		}
	}
	return time.Time{}, nil
}

// Bind subscribes the handler to the customer events.
func (h *CustomerEventHandler) Bind(consumer rabbitmq.Consumer) error {
	for _, key := range []string{CustomerCreatedEvent, CustomerUpdatedEvent} {
		if err := consumer.Subscribe(key, h.HandleCustomer); err != nil {
			return fmt.Errorf("failed to bind %s: %w", key, err)
		}
	}
	return nil
}
