package usecase

import (
	"context"

	"tmf/services/qualification/internal/core/domain"
	"tmf/services/qualification/internal/core/ports"
)

// PricingCalculator reads the list price shown on qualification offers. It applies no
// customer-specific adjustment: tier discounts and tax belong to services/pricing.
type PricingCalculator struct {
	catalogClient ports.CatalogPricingClient
}

// NewPricingCalculator creates a new pricing calculator
func NewPricingCalculator(catalogClient ports.CatalogPricingClient) *PricingCalculator {
	return &PricingCalculator{catalogClient: catalogClient}
}

// CalculateGenericPrice returns the offering's catalog base price, the same for every caller.
func (p *PricingCalculator) CalculateGenericPrice(
	ctx context.Context,
	offeringID string,
) (*domain.Price, error) {
	offering, err := p.catalogClient.GetOffering(ctx, offeringID)
	if err != nil {
		return nil, err
	}

	return &domain.Price{
		Amount:      offering.BasePrice,
		Currency:    offering.Currency,
		TaxIncluded: false,
	}, nil
}
