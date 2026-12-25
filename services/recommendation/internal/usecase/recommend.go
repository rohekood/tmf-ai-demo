// Package usecase gathers the data a recommendation is computed from and applies the rules.
package usecase

import (
	"context"

	"tmf/services/recommendation/internal/core/domain"
	"tmf/services/recommendation/internal/core/ports"
)

// Service is the Recommender over the three data sources.
type Service struct {
	catalog   ports.Catalog
	customers ports.Customers
	holdings  ports.Holdings
}

var _ ports.Recommender = (*Service)(nil)

// New returns the service reading the catalog, the customer and the customer's products.
func New(catalog ports.Catalog, customers ports.Customers, holdings ports.Holdings) *Service {
	return &Service{catalog: catalog, customers: customers, holdings: holdings}
}

// Recommend reads the customer first (an unknown customer fails before any other read), then
// what they hold and the catalog. A failed read fails the whole call: offering an acquisition to
// a customer whose holdings could not be read would be wrong, so there is no partial answer.
func (s *Service) Recommend(ctx context.Context, customerID string, limit int) ([]domain.Item, error) {
	customer, err := s.customers.Customer(ctx, customerID)
	if err != nil {
		return nil, err
	}
	owned, err := s.holdings.HeldOfferings(ctx, customerID)
	if err != nil {
		return nil, err
	}
	offerings, err := s.catalog.Offerings(ctx)
	if err != nil {
		return nil, err
	}
	return domain.Recommend(domain.Input{Customer: customer, Owned: owned, Catalog: offerings}, limit), nil
}
