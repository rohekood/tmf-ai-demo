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
	// redelivered event creates nothing twice.
	CreateAgreement(ctx context.Context, a domain.Agreement) error
	// GetAgreement returns the agreement with the id, or domain.ErrNotFound.
	GetAgreement(ctx context.Context, id string) (domain.Agreement, error)
	// ListAgreements returns agreements newest first.
	ListAgreements(ctx context.Context, f Filter, offset, limit int) ([]domain.Agreement, error)
	// SaveSignature stores the signature fields of a, only while the stored signature state is
	// still from; otherwise (answered concurrently) it returns domain.ErrInvalidTransition.
	SaveSignature(ctx context.Context, a domain.Agreement, from string) error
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
	// written (empty: digital).
	SignAgreement(ctx context.Context, id, state, representation string) (domain.Agreement, error)
}
