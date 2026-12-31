package usecase

import (
	"context"
	"fmt"
	"time"

	"tmf/services/credit-check/internal/core/domain"
	"tmf/services/credit-check/internal/core/ports"
)

// RecordCustomerSince keeps the credit-history store's customer-since date up to date from the
// customer events, so the tenure of a customer that existed before the store (or was never
// seeded by the operator) is still known.
type RecordCustomerSince struct{ store ports.CustomerSinceStore }

// NewRecordCustomerSince wires the use case to the store it writes the date to.
func NewRecordCustomerSince(store ports.CustomerSinceStore) *RecordCustomerSince {
	return &RecordCustomerSince{store: store}
}

// RecordCustomerSince implements ports.CustomerEventUseCase.
func (u *RecordCustomerSince) RecordCustomerSince(ctx context.Context, customerID string, since time.Time) error {
	customerID = domain.CanonicalCustomerID(customerID)
	if customerID == "" {
		return fmt.Errorf("%w: customer id is required", domain.ErrInvalidCustomerEvent)
	}
	if since.IsZero() {
		return fmt.Errorf("%w: no start date for customer %s", domain.ErrInvalidCustomerEvent, customerID)
	}
	if err := u.store.RecordCustomerSince(ctx, customerID, since); err != nil {
		return fmt.Errorf("record customer since: %w", err)
	}
	return nil
}
