// Package usecase gathers the data a recommendation is computed from and applies the rules.
package usecase

import (
	"context"
	"log/slog"
	"math"
	"time"

	"tmf/services/recommendation/internal/core/domain"
	"tmf/services/recommendation/internal/core/ports"
)

// Service is the Recommender over the three data sources.
type Service struct {
	catalog   ports.Catalog
	customers ports.Customers
	holdings  ports.Holdings
	ranker    ports.Ranker
	timeout   time.Duration
}

// Option configures the Service.
type Option func(*Service)

// WithRanker re-orders the rule candidates with r, giving it at most timeout per call. Any
// error, timeout or bad answer keeps the rule order. Without it the rule order is the answer.
func WithRanker(r ports.Ranker, timeout time.Duration) Option {
	return func(s *Service) { s.ranker, s.timeout = r, timeout }
}

var _ ports.Recommender = (*Service)(nil)

// New returns the service reading the catalog, the customer and the customer's products.
func New(catalog ports.Catalog, customers ports.Customers, holdings ports.Holdings, opts ...Option) *Service {
	s := &Service{catalog: catalog, customers: customers, holdings: holdings}
	for _, o := range opts {
		o(s)
	}
	return s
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
	in := domain.Input{Customer: customer, Owned: owned, Catalog: offerings}
	if s.ranker == nil {
		return domain.Recommend(in, limit), nil
	}
	// The rules stay the candidate generator and the guard rails; the ranker only re-orders
	// what they produced, and the limit applies after the re-ordering.
	// A request that returns nothing must not spend a ranker (provider) call.
	if limit < 1 {
		return nil, nil
	}
	items := domain.Recommend(in, math.MaxInt)
	items = s.rank(ctx, in, items)
	if len(items) > limit {
		items = items[:limit]
	}
	return items, nil
}

// rank re-orders items with the ranker, or returns them unchanged (the rule order) when the
// ranker fails, runs out of time or names an offering that is not a candidate.
func (s *Service) rank(ctx context.Context, in domain.Input, items []domain.Item) []domain.Item {
	if len(items) < 2 {
		return items
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	ids, err := s.ranker.Rank(ctx, domain.NewRankRequest(in, items))
	if err == nil {
		var ranked []domain.Item
		if ranked, err = domain.Reorder(items, ids); err == nil {
			return ranked
		}
	}
	slog.Warn("Ranker unusable, keeping the rule order", "error", err)
	return items
}
