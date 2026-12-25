// Package ports declares what the use cases need from the outside: the service repository.
package ports

import (
	"context"

	"tmf/services/service-inventory/internal/core/domain"
)

// Repository is the secondary port: the stored services.
type Repository interface {
	// CreateServices stores the services unless a service already exists for the same
	// (ServiceOrderID, ServiceOrderItemID), so a redelivered event creates nothing twice.
	CreateServices(ctx context.Context, services []domain.Service) error
	// GetService returns the service with the id, or domain.ErrNotFound.
	GetService(ctx context.Context, id string) (domain.Service, error)
	// ListServices returns services newest first, keeping only those matching the filter's non-empty
	// fields. total is the number of services matching the filter, ignoring paging.
	ListServices(ctx context.Context, f domain.Filter, offset, limit int) (services []domain.Service, total int, err error)
}

// ServiceUseCase is the primary port.
type ServiceUseCase interface {
	// ServiceOrderStateChanged handles evt.service.order.state.changed: a completed service order
	// creates its active services, one per "add" item, idempotently on (service order id, item id);
	// any other state is ignored.
	ServiceOrderStateChanged(ctx context.Context, evt domain.ServiceOrderEvent) error
	GetService(ctx context.Context, id string) (domain.Service, error)
	// ListServices returns one page of services and the total matching the filter.
	ListServices(ctx context.Context, f domain.Filter, offset, limit int) (services []domain.Service, total int, err error)
}
