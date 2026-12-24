// Package ports declares what the service catalog's use case needs from the outside (storage,
// transactions) and what its HTTP adapter needs from the use case.
package ports

import (
	"context"

	"tmf/services/service-catalog/internal/core/domain"
)

// ListFilter selects and pages ServiceSpecifications. An empty string matches everything.
type ListFilter struct {
	Name            string
	Version         string
	LifecycleStatus string
	Type            string
	Offset          int
	Limit           int
}

// SpecificationRepository stores ServiceSpecifications together with their relationships.
// Not found, duplicates (name + version) and a specification other ones still relate to are
// reported as domain.ErrNotFound, domain.ErrAlreadyExists and domain.ErrInUse; a relationship
// to a specification that does not exist is a domain.ValidationError.
type SpecificationRepository interface {
	Create(ctx context.Context, spec *domain.ServiceSpecification) error
	Get(ctx context.Context, id string) (*domain.ServiceSpecification, error)
	// List returns the requested page and the number of specifications that match the filter.
	List(ctx context.Context, filter ListFilter) ([]*domain.ServiceSpecification, int, error)
	// Update replaces every writable field and the relationships of spec.ID.
	Update(ctx context.Context, spec *domain.ServiceSpecification) error
	Delete(ctx context.Context, id string) error
	// LockWrites serialises this transaction with every other one that took the lock, until it
	// ends: a write that reads the relationship graph (or the row it replaces) and then writes
	// must hold it, or two concurrent ones can each pass a check the other invalidates.
	LockWrites(ctx context.Context) error
}

// TransactionManager runs fn in one database transaction, attributed to the user in ctx.
type TransactionManager interface {
	Run(ctx context.Context, fn func(ctx context.Context) error) error
}

// SpecificationService is the use case the HTTP adapter calls.
type SpecificationService interface {
	Create(ctx context.Context, spec domain.ServiceSpecification) (*domain.ServiceSpecification, error)
	Get(ctx context.Context, id string) (*domain.ServiceSpecification, error)
	List(ctx context.Context, filter ListFilter) ([]*domain.ServiceSpecification, int, error)
	Patch(ctx context.Context, id string, patch domain.SpecificationPatch) (*domain.ServiceSpecification, error)
	Delete(ctx context.Context, id string) error
}
