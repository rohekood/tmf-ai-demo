package ports

import (
	"context"
)

// CatalogPricingClient defines the interface for querying product catalog for pricing
type CatalogPricingClient interface {
	// GetOffering retrieves a product offering with base price
	GetOffering(ctx context.Context, offeringID string) (*Offering, error)
}

// Offering represents a product offering from the catalog
type Offering struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	BasePrice float64 `json:"basePrice"`
	Currency  string  `json:"currency"`
}
