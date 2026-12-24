// Package ports declares what the use cases need from the outside: the agreement repository and
// the source of completed orders.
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
	// AddPendingOrder records a completed order whose agreement is still missing; recording it
	// again only refreshes the error.
	AddPendingOrder(ctx context.Context, orderID, sagaID, cause string) error
	// ListPendingOrders returns up to limit pending orders, least recently attempted first
	// (so a row that keeps failing does not hold back newer ones).
	ListPendingOrders(ctx context.Context, limit int) ([]domain.PendingOrder, error)
	// DeletePendingOrder forgets a pending order (its agreement exists, or it can never succeed).
	DeletePendingOrder(ctx context.Context, orderID string) error
}

// OrderSource reads a completed order from Order Management.
type OrderSource interface {
	// GetOrder returns the order with the id, or domain.ErrOrderNotFound.
	GetOrder(ctx context.Context, id string) (domain.Order, error)
}

// AgreementUseCase is the primary port.
type AgreementUseCase interface {
	// OrderCompleted handles evt.order.saga.status.changed: for a COMPLETED saga it creates the
	// order's agreement; any other status is ignored.
	OrderCompleted(ctx context.Context, evt domain.OrderCompletedEvent) error
	GetAgreement(ctx context.Context, id string) (domain.Agreement, error)
	ListAgreements(ctx context.Context, f Filter, offset, limit int) ([]domain.Agreement, error)
	// SignAgreement answers the agreement: state signed or declined, representation digital or
	// written (empty: digital).
	SignAgreement(ctx context.Context, id, state, representation string) (domain.Agreement, error)
	// ReconcilePending retries up to limit orders whose agreement could not be created when their
	// event was handled (an Order Management outage longer than the consumer's retries) and
	// returns how many now have their agreement.
	ReconcilePending(ctx context.Context, limit int) (int, error)
}
