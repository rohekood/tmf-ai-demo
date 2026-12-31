// Package ports declares what the use cases need from the outside: the service repository.
package ports

import (
	"context"
	"time"

	"tmf/services/service-inventory/internal/core/domain"
)

// Repository is the secondary port: the stored services.
type Repository interface {
	// CreateServices stores the services unless a service already exists for the same
	// (ServiceOrderID, ServiceOrderItemID), so a redelivered event creates nothing twice.
	CreateServices(ctx context.Context, services []domain.Service) error
	// TerminateForProductOrder records the product order as cancelled and moves every service of it that
	// is not yet terminated to terminated, returning how many it moved. It is idempotent, and a
	// service created for the order afterwards (a completed event that overtakes the cancel) is
	// created terminated by CreateServices. at is the new updated_at.
	TerminateForProductOrder(ctx context.Context, productOrderID string, at time.Time) (int, error)
	// TerminateServices records every target as terminated and moves the service of each that is not
	// yet terminated to terminated, returning how many it moved. It is idempotent, and a service
	// created for a target afterwards (the completed event of its service order overtaken by the
	// termination) is created terminated by CreateServices. at is the new updated_at.
	TerminateServices(ctx context.Context, targets []domain.Target, at time.Time) (int, error)
	// GetService returns the service with the id, or domain.ErrNotFound.
	GetService(ctx context.Context, id string) (domain.Service, error)
	// ListServices returns services newest first, keeping only those matching the filter's non-empty
	// fields. total is the number of services matching the filter, ignoring paging.
	ListServices(ctx context.Context, f domain.Filter, offset, limit int) (services []domain.Service, total int, err error)
	// EraseCustomer is the erase of docs/architecture/PERSONAL_DATA.md section 4 in one transaction:
	// the customer's services (in any state) get one fresh tombstone owner id, the audit rows of the
	// customer are redacted (audit.redact_subject) and the tombstone ledger gets the customer.
	// Idempotent: a second call, or an unknown customer, changes nothing and returns zero counts.
	EraseCustomer(ctx context.Context, customerID string) (domain.ErasureResult, error)
}

// ServiceUseCase is the primary port.
type ServiceUseCase interface {
	// ServiceOrderStateChanged handles evt.service.order.state.changed: a completed service order
	// creates its active services, one per "add" item, idempotently on (service order id, item id),
	// and terminates the services its "delete" items name; any other state is ignored.
	ServiceOrderStateChanged(ctx context.Context, evt domain.ServiceOrderEvent) error
	// ProductOrderCancelled handles evt.order.management.cancelled: a cancelled product order
	// (result cancelled or already_cancelled) terminates its services, idempotently; not_found is
	// ignored.
	ProductOrderCancelled(ctx context.Context, evt domain.ProductOrderCancelledEvent) error
	// EraseCustomer handles evt.customer.deleted: it erases the customer (Repository.EraseCustomer)
	// and then publishes the confirmation evt.privacy.customer.erased, on every call, so a lost
	// confirmation is repeated by the redelivery. Any error is retried.
	EraseCustomer(ctx context.Context, customerID string) error
	GetService(ctx context.Context, id string) (domain.Service, error)
	// ListServices returns one page of services and the total matching the filter.
	ListServices(ctx context.Context, f domain.Filter, offset, limit int) (services []domain.Service, total int, err error)
}
