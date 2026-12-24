// Package ports declares what the use cases need from the outside: the replica and outbox
// repository.
package ports

import (
	"context"

	"tmf/services/pricing/internal/core/domain"
)

// Repository is the secondary port: the price replica, the customer-tier replica and the
// transactional outbox.
type Repository interface {
	// UpsertPrice stores the list price of an offering (insert or replace).
	UpsertPrice(ctx context.Context, price domain.ListPrice) error
	// GetPrices returns the replicated prices of the offerings, keyed by offering id; offerings
	// without a price are absent from the map.
	GetPrices(ctx context.Context, offeringIDs []string) (map[string]domain.ListPrice, error)
	// UpsertCustomerTier stores the tier of a customer (insert or replace).
	UpsertCustomerTier(ctx context.Context, customerID, tier string) error
	// GetCustomerTier returns the replicated tier of a customer; found is false when the
	// customer has not been replicated.
	GetCustomerTier(ctx context.Context, customerID string) (tier string, found bool, err error)
	// SaveEvents writes outbox events; the outbox worker relays them to the broker.
	SaveEvents(ctx context.Context, events []domain.OutboxEvent) error
}

// SyncCatalogUseCase keeps the price replica current.
type SyncCatalogUseCase interface {
	SyncOffering(ctx context.Context, offeringID string, amount float64, currency string) error
}

// SyncCustomerUseCase keeps the customer-tier replica current.
type SyncCustomerUseCase interface {
	SyncCustomerTier(ctx context.Context, customerID, tier string) error
}

// PriceCartUseCase prices a cart and answers with cmd.cart.price.update.
type PriceCartUseCase interface {
	PriceCart(ctx context.Context, session domain.CartSession) error
}
