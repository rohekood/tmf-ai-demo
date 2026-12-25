package usecase

import (
	"context"
	"fmt"

	"tmf/services/product-configurator/internal/core/domain"
	"tmf/services/product-configurator/internal/core/ports"
)

// Limits of one configuration: its lines.
const (
	MaxItems = 200
	// MaxIDLen bounds an offering id of a configuration line.
	MaxIDLen = 128
)

// Configurator checks configurations against the catalog and the Active policies.
type Configurator struct {
	repo    ports.PolicyRepository
	catalog ports.Catalog
}

var _ ports.Configurator = (*Configurator)(nil)

// NewConfigurator returns the configuration check use case.
func NewConfigurator(repo ports.PolicyRepository, catalog ports.Catalog) *Configurator {
	return &Configurator{repo: repo, catalog: catalog}
}

// Check validates the shape of the configuration, then reads the catalog and the policies and
// applies the rules. A catalog that cannot be read fails the check (domain.ErrDependency): a
// configuration is never called valid on a guess. A policy store that cannot be read fails it
// too, for the same reason.
func (u *Configurator) Check(ctx context.Context, items []domain.Item) ([]domain.Violation, error) {
	if len(items) == 0 || len(items) > MaxItems {
		return nil, fmt.Errorf("%w: configurationItem must hold 1 to %d items", domain.ErrInvalid, MaxItems)
	}
	for i, it := range items {
		if it.OfferingID == "" || len(it.OfferingID) > MaxIDLen {
			return nil, fmt.Errorf("%w: configurationItem[%d].productOffering.id must be 1 to %d characters", domain.ErrInvalid, i, MaxIDLen)
		}
		if it.Quantity < 1 || it.Quantity > domain.MaxQuantity {
			return nil, fmt.Errorf("%w: configurationItem[%d].quantity must be between 1 and %d", domain.ErrInvalid, i, domain.MaxQuantity)
		}
	}
	offerings, err := u.catalog.Offerings(ctx)
	if err != nil {
		return nil, err
	}
	policies, err := u.repo.ListActive(ctx)
	if err != nil {
		return nil, fmt.Errorf("read policies: %w", err)
	}
	return domain.Check(items, offerings, policies), nil
}
