// Package ports declares what the adapters of the Product Configurator call and implement.
package ports

import (
	"context"

	"tmf/services/product-configurator/internal/core/domain"
)

// PolicyRepository is the policy store.
type PolicyRepository interface {
	Create(ctx context.Context, p domain.Policy) error
	// Get returns domain.ErrNotFound for an unknown id.
	Get(ctx context.Context, id string) (domain.Policy, error)
	// List returns policies ordered by name then id; status "" lists every status.
	List(ctx context.Context, status string, offset, limit int) ([]domain.Policy, error)
	// ListActive returns every Active policy, ordered by name then id.
	ListActive(ctx context.Context) ([]domain.Policy, error)
	// Update overwrites the stored policy; domain.ErrNotFound when it is gone.
	Update(ctx context.Context, p domain.Policy) error
	// Delete returns domain.ErrNotFound for an unknown id.
	Delete(ctx context.Context, id string) error
}

// Catalog reads every product offering (any lifecycle state) with its category names.
type Catalog interface {
	Offerings(ctx context.Context) ([]domain.Offering, error)
}

// PolicyPatch is a partial update: nil fields stay as they are.
type PolicyPatch struct {
	Name        *string
	Description *string
	Status      *string
	Rules       *[]domain.Rule
}

// Policies is the policy use case surface (the TMF644 subset).
type Policies interface {
	// Create and Patch store the policy and return warnings (never errors) for rule references
	// the catalog does not have, or one warning when the catalog cannot be read to check them.
	Create(ctx context.Context, p domain.Policy) (domain.Policy, []string, error)
	Get(ctx context.Context, id string) (domain.Policy, error)
	List(ctx context.Context, status string, offset, limit int) ([]domain.Policy, error)
	Patch(ctx context.Context, id string, patch PolicyPatch) (domain.Policy, []string, error)
	Delete(ctx context.Context, id string) error
}

// Configurator is the configuration check use case surface.
type Configurator interface {
	// Check returns the violations of the configuration (none: valid), domain.ErrInvalid for a
	// malformed one, or domain.ErrDependency when the catalog cannot be read.
	Check(ctx context.Context, items []domain.Item) ([]domain.Violation, error)
}
