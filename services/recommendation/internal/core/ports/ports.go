// Package ports declares what the adapters of the Recommendation service call and implement.
package ports

import (
	"context"

	"tmf/services/recommendation/internal/core/domain"
)

// Catalog reads every product offering (any lifecycle state) with its categories and prices.
type Catalog interface {
	Offerings(ctx context.Context) ([]domain.Offering, error)
}

// Customers reads a customer. It returns domain.ErrCustomerNotFound for an unknown id.
type Customers interface {
	Customer(ctx context.Context, id string) (domain.Customer, error)
}

// Holdings reads the ids of the offerings a customer holds as products.
type Holdings interface {
	HeldOfferings(ctx context.Context, customerID string) ([]string, error)
}

// Recommender is the use case surface.
type Recommender interface {
	// Recommend returns up to limit rule-based offers for the customer, or
	// domain.ErrCustomerNotFound / domain.ErrDependency.
	Recommend(ctx context.Context, customerID string, limit int) ([]domain.Item, error)
}

// Ranker orders the candidate offerings the rules produced, best first, for one customer. It
// returns offering ids taken from req.Candidates; it must not see or return anything else. A
// Ranker may fail or answer a bad order: the use case then falls back to the rule order.
type Ranker interface {
	Rank(ctx context.Context, req domain.RankRequest) ([]string, error)
}
