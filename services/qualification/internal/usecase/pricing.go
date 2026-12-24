package usecase

import (
	"context"
	"math"

	"tmf/services/qualification/internal/core/domain"
	"tmf/services/qualification/internal/core/ports"
)

// PricingCalculator calculates customer-specific prices
type PricingCalculator struct {
	catalogClient  ports.CatalogPricingClient
	customerClient ports.CustomerPricingClient
}

// NewPricingCalculator creates a new pricing calculator
func NewPricingCalculator(catalogClient ports.CatalogPricingClient, customerClient ports.CustomerPricingClient) *PricingCalculator {
	return &PricingCalculator{
		catalogClient:  catalogClient,
		customerClient: customerClient,
	}
}

// CalculateGenericPrice returns the offering's catalog base price without any
// customer-specific adjustment. It is used for anonymous (unauthenticated)
// qualification, where no customer — and therefore no segment/tier — is known.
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

// CalculatePrice calculates customer-specific price for an offering
func (p *PricingCalculator) CalculatePrice(
	ctx context.Context,
	offeringID string,
	customerID string,
) (*domain.Price, error) {
	// 1. Get offering base price from catalog
	offering, err := p.catalogClient.GetOffering(ctx, offeringID)
	if err != nil {
		return nil, err
	}

	// 2. Get customer tier
	customer, err := p.customerClient.GetCustomer(ctx, customerID)
	if err != nil {
		return nil, err
	}

	// 3. Apply tier discount, rounded to cents step by step exactly as services/pricing does
	// (domain.Calculate), which is authoritative for the money rule: the discount is rounded,
	// then the unit price. A VIP 19.99 is 15.99, not 15.992.
	finalPrice := offering.BasePrice
	if rate := getTierDiscount(customer.Tier); rate > 0 {
		finalPrice = roundToCents(finalPrice - roundToCents(finalPrice*rate))
	}

	return &domain.Price{
		Amount:      finalPrice,
		Currency:    offering.Currency,
		TaxIncluded: false, // tax is added by services/pricing (gap-023-tax-calculation); this copy goes with gap-023-tier-discounts-to-pricing
	}, nil
}

// roundToCents rounds half away from zero to cents (the precision of every amount column).
func roundToCents(v float64) float64 { return math.Round(v*100) / 100 }

// getTierDiscount returns the discount percentage for a customer tier
func getTierDiscount(tier string) float64 {
	switch tier {
	case "VIP":
		return 0.20 // 20% discount
	case "Premium":
		return 0.10 // 10% discount
	case "Standard":
		return 0.00 // No discount
	default:
		return 0.00
	}
}
