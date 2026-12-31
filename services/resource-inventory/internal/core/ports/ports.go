// Package ports declares what the use cases need from the outside: the resource repository.
package ports

import (
	"context"
	"time"

	"tmf/services/resource-inventory/internal/core/domain"
)

// Repository is the secondary port: the stored resources.
type Repository interface {
	// CreateResources stores the resources unless one already exists for the same
	// (ResourceOrderID, ResourceOrderItemID), so a redelivered event creates nothing twice.
	CreateResources(ctx context.Context, resources []domain.Resource) error
	// ReleaseResources, in one transaction, stores the given retired resources of the order unless
	// they exist (a cancellation that arrives before the completion it cancels) and retires the
	// resources of the items they name that are not retired yet at the given time (every resource of
	// the order when retired is empty). An order released item by item keeps the others. Repeating it changes nothing.
	ReleaseResources(ctx context.Context, resourceOrderID string, retired []domain.Resource, at time.Time) error
	// ActivateResources, in one transaction, records that the activation with the externalId
	// completed and moves every reserved or installed resource with that externalId in service at
	// the given time; resources recorded later with that externalId are put in service when they
	// are created. Retired and in-service resources are untouched, so repeating it changes nothing.
	ActivateResources(ctx context.Context, externalID string, at time.Time) error
	// GetResource returns the resource with the id, or domain.ErrNotFound.
	GetResource(ctx context.Context, id string) (domain.Resource, error)
	// ListResources returns resources newest first, keeping only those matching the filter's
	// non-empty fields. total is the number of resources matching the filter, ignoring paging.
	ListResources(ctx context.Context, f domain.Filter, offset, limit int) (resources []domain.Resource, total int, err error)
}

// ResourceUseCase is the primary port.
type ResourceUseCase interface {
	// ResourceOrderCompleted handles evt.resource.order.completed: it records one reserved resource
	// per "add" item, idempotently on (resource order id, item id).
	ResourceOrderCompleted(ctx context.Context, evt domain.ResourceOrderEvent) error
	// ResourceOrderCancelled handles evt.resource.order.cancelled: the order's resources are
	// retired, idempotently and whether or not the completion was seen first.
	ResourceOrderCancelled(ctx context.Context, evt domain.ResourceOrderEvent) error
	// ServiceActivationCompleted handles evt.service.activation.completed: the resources of the
	// activation's service order item go in service, idempotently and whether or not the resource
	// order's completion was seen first.
	ServiceActivationCompleted(ctx context.Context, evt domain.ServiceActivationEvent) error
	GetResource(ctx context.Context, id string) (domain.Resource, error)
	// ListResources returns one page of resources and the total matching the filter.
	ListResources(ctx context.Context, f domain.Filter, offset, limit int) (resources []domain.Resource, total int, err error)
}
