// Package ports declares what the use cases need from the outside: the replica and outbox
// repository.
package ports

import (
	"context"
	"time"

	"tmf/services/pricing/internal/core/domain"
)

// Repository is the secondary port: the price replica, the customer-tier replica and the
// transactional outbox.
type Repository interface {
	// UpsertPrice stores the list price of an offering (insert, or replace when price.UpdatedAt
	// is strictly newer than the stored state: an older or repeated event changes nothing).
	UpsertPrice(ctx context.Context, price domain.ListPrice) error
	// RemovePrice deactivates the price of an offering as of at (the offering lost its price or
	// was deleted). The row is kept as a tombstone so an older event cannot bring the price back;
	// like UpsertPrice it only applies when at is strictly newer than the stored state.
	RemovePrice(ctx context.Context, offeringID string, at time.Time) error
	// GetPrices returns the active replicated prices of the offerings, keyed by offering id;
	// offerings without an active price are absent from the map.
	GetPrices(ctx context.Context, offeringIDs []string) (map[string]domain.ListPrice, error)
	// UpsertCustomerTier stores the tier of a customer (insert, or replace when at is strictly
	// newer than the stored state: an older or repeated event changes nothing).
	UpsertCustomerTier(ctx context.Context, customerID, tier string, at time.Time) error
	// GetCustomerTier returns the replicated tier of a customer; found is false when the
	// customer has not been replicated.
	GetCustomerTier(ctx context.Context, customerID string) (tier string, found bool, err error)
	// SaveEvents writes outbox events; the outbox worker relays them to the broker.
	SaveEvents(ctx context.Context, events []domain.OutboxEvent) error
}

// SyncCatalogUseCase keeps the price replica current.
type SyncCatalogUseCase interface {
	// SyncOffering replicates the price of an offering as of at (the event's timestamp).
	SyncOffering(ctx context.Context, offeringID string, amount float64, currency string, at time.Time) error
	// RemoveOffering stops the offering from pricing carts, as of at.
	RemoveOffering(ctx context.Context, offeringID string, at time.Time) error
}

// SyncCustomerUseCase keeps the customer-tier replica current.
type SyncCustomerUseCase interface {
	SyncCustomerTier(ctx context.Context, customerID, tier string, at time.Time) error
}

// PriceCartUseCase prices a cart and answers with cmd.cart.price.update.
type PriceCartUseCase interface {
	PriceCart(ctx context.Context, session domain.CartSession) error
}
