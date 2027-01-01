package handler

import (
	"context"
	"fmt"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/customer-engagement/internal/core/ports"
)

// CustomerDeletedEvent is the event that means: erase this customer from every service
// (docs/interfaces/customer-erasure.json, docs/architecture/PERSONAL_DATA.md 4.2).
const CustomerDeletedEvent = "evt.customer.deleted"

// ErasureHandler consumes evt.customer.deleted on the service's own erasure queue.
type ErasureHandler struct{ uc ports.ErasureUseCase }

// NewErasureHandler wires the handler to its use case.
func NewErasureHandler(uc ports.ErasureUseCase) *ErasureHandler { return &ErasureHandler{uc: uc} }

// HandleCustomerDeleted erases the customer. A body that is not {"id": <string of 1-255
// characters>} is dead-lettered without retries (rabbitmq.Permanent); any failure of the erase or
// of the confirmation is retried, and only a committed erase is acknowledged.
func (h *ErasureHandler) HandleCustomerDeleted(ctx context.Context, payload []byte) error {
	return erasure.Handler(h.uc.EraseCustomer)(ctx, payload)
}

// Bind subscribes the handler to evt.customer.deleted.
func (h *ErasureHandler) Bind(consumer rabbitmq.Consumer) error {
	if err := consumer.Subscribe(CustomerDeletedEvent, h.HandleCustomerDeleted); err != nil {
		return fmt.Errorf("failed to bind %s: %w", CustomerDeletedEvent, err)
	}
	return nil
}
