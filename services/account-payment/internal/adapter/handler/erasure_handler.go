package handler

import (
	"context"
	"fmt"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/account-payment/internal/core/ports"
)

// CustomerDeletedEvent is the event that means: erase this customer from every service
// (docs/interfaces/customer-erasure.json, docs/architecture/PERSONAL_DATA.md 4.2).
const CustomerDeletedEvent = "evt.customer.deleted"

// ErasureHandler consumes evt.customer.deleted.
type ErasureHandler struct{ eraser ports.CustomerEraser }

// NewErasureHandler wires the handler to the erase.
func NewErasureHandler(eraser ports.CustomerEraser) *ErasureHandler {
	return &ErasureHandler{eraser: eraser}
}

// HandleCustomerDeleted erases the customer. A body that is not {"id": <string of 1-255
// characters>} is dead-lettered without retries (rabbitmq.Permanent); a failed erase is retried and
// only a committed one is acknowledged.
func (h *ErasureHandler) HandleCustomerDeleted(ctx context.Context, payload []byte) error {
	return erasure.Handler(h.eraser.EraseCustomer)(ctx, payload)
}

// Bind subscribes the handler to evt.customer.deleted.
func (h *ErasureHandler) Bind(consumer rabbitmq.Consumer) error {
	if err := consumer.Subscribe(CustomerDeletedEvent, h.HandleCustomerDeleted); err != nil {
		return fmt.Errorf("failed to bind %s: %w", CustomerDeletedEvent, err)
	}
	return nil
}
