// Package ports declares what the use cases need from the outside: the product repository.
package ports

import (
	"context"
	"time"

	"tmf/services/product-inventory/internal/core/domain"
)

// Repository is the secondary port: the stored products.
type Repository interface {
	// CreateProducts stores the products unless a product already exists for the same
	// (OrderID, OrderItemID), so a redelivered event creates nothing twice.
	CreateProducts(ctx context.Context, products []domain.Product) error
	// TerminateProducts ends the products in one transaction: each becomes terminated with
	// terminationDate at, unless it is already (idempotent: nothing changes, so the first date
	// stands). A product that does not exist is domain.ErrNotFound and one that belongs to another
	// customer than customerID domain.ErrInvalidEvent; either rolls the whole call back.
	TerminateProducts(ctx context.Context, customerID string, productIDs []string, at time.Time) error
	// GetProduct returns the product with the id, or domain.ErrNotFound.
	GetProduct(ctx context.Context, id string) (domain.Product, error)
	// ListProducts returns products newest first; a non-empty customerID keeps only that
	// customer's products. total is the number of products matching the filter, ignoring paging.
	ListProducts(ctx context.Context, customerID string, offset, limit int) (products []domain.Product, total int, err error)
	// EraseCustomer is the erase of docs/architecture/PERSONAL_DATA.md section 4 in one transaction:
	// the customer's products get one fresh tombstone owner id, the audit rows of the customer are
	// redacted (audit.redact_subject) and the tombstone ledger gets the customer. Idempotent: a
	// second call, or an unknown customer, changes nothing and returns zero counts.
	EraseCustomer(ctx context.Context, customerID string) (domain.ErasureResult, error)
}

// ProductUseCase is the primary port.
type ProductUseCase interface {
	// OrderCompleted handles evt.order.management.completed: it creates the order's products, one
	// per item, idempotently on (order id, order item id).
	OrderCompleted(ctx context.Context, evt domain.OrderCompletedEvent) error
	// TerminationRequested handles evt.order.management.termination.requested: the products named
	// by the delete items become terminated, idempotently. An event that can never be processed is
	// domain.ErrInvalidEvent, an unknown product domain.ErrNotFound.
	TerminationRequested(ctx context.Context, evt domain.TerminationRequestedEvent) error
	// EraseCustomer handles evt.customer.deleted: it erases the customer (Repository.EraseCustomer)
	// and then publishes the confirmation evt.privacy.customer.erased, on every call, so a lost
	// confirmation is repeated by the redelivery. Any error is retried.
	EraseCustomer(ctx context.Context, customerID string) error
	GetProduct(ctx context.Context, id string) (domain.Product, error)
	// ListProducts returns one page of products and the total matching the filter.
	ListProducts(ctx context.Context, customerID string, offset, limit int) (products []domain.Product, total int, err error)
}
