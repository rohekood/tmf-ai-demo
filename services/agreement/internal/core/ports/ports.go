// Package ports declares what the use cases need from the outside: the agreement repository.
package ports

import (
	"context"

	"tmf/services/agreement/internal/core/domain"
)

// Filter narrows a list of agreements; an empty field keeps everything.
type Filter struct {
	// CustomerID keeps only that customer's agreements.
	CustomerID string
	// OrderID keeps only the agreement of that product order.
	OrderID string
}

// Repository is the secondary port: the stored agreements.
type Repository interface {
	// CreateAgreement stores the agreement unless one already exists for the same OrderID, so a
	// redelivered event creates nothing twice. When the tombstone ledger holds the agreement's
	// customer (an order completed after the customer was erased, PERSONAL_DATA.md 4.5) it stores
	// the agreement anonymised under a tombstone id of its own instead, never under the customer's.
	CreateAgreement(ctx context.Context, a domain.Agreement) error
	// GetAgreement returns the agreement with the id, or domain.ErrNotFound.
	GetAgreement(ctx context.Context, id string) (domain.Agreement, error)
	// ListAgreements returns agreements newest first.
	ListAgreements(ctx context.Context, f Filter, offset, limit int) ([]domain.Agreement, error)
	// SaveSignature stores the signature fields of a, only while the stored signature state is
	// still from; otherwise (answered concurrently) it returns domain.ErrInvalidTransition. It never
	// writes to an anonymised agreement: that returns domain.ErrCustomerErased.
	SaveSignature(ctx context.Context, a domain.Agreement, from string) error
}

// ErasureStore erases the data of a customer who was deleted (docs/architecture/PERSONAL_DATA.md 4).
type ErasureStore interface {
	// EraseCustomer is the whole erase in one transaction (4.3): the customer's agreements are
	// anonymised and kept for the legal period (4.6, 4.7), the audit rows are redacted and the
	// customer is written to the tombstone ledger. It is idempotent: a second call changes nothing.
	EraseCustomer(ctx context.Context, customerID string) (domain.ErasureResult, error)
}

// ErasureUseCase is what the evt.customer.deleted consumer needs.
type ErasureUseCase interface {
	// EraseCustomer erases the customer and confirms it (evt.privacy.customer.erased).
	EraseCustomer(ctx context.Context, customerID string) error
}

// AgreementUseCase is the primary port.
type AgreementUseCase interface {
	// OrderCompleted handles evt.order.management.completed: it creates the order's
	// agreement (idempotent per order). domain.ErrInvalidEvent marks an event that can never succeed.
	OrderCompleted(ctx context.Context, evt domain.OrderCompletedEvent) error
	// GetAgreement returns the agreement, or domain.ErrNotFound. The id is expected to be a
	// canonical UUID: the REST handler refuses any other spelling before calling.
	GetAgreement(ctx context.Context, id string) (domain.Agreement, error)
	ListAgreements(ctx context.Context, f Filter, offset, limit int) ([]domain.Agreement, error)
	// SignAgreement answers the agreement: state signed or declined, representation digital or
	// written (empty: digital). An agreement anonymised by an erase answers domain.ErrCustomerErased.
	SignAgreement(ctx context.Context, id, state, representation string) (domain.Agreement, error)
}
