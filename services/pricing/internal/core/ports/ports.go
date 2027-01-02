// Package ports declares what the use cases need from the outside: the replica and outbox
// repository.
package ports

import (
	"context"
	"time"

	"tmf/services/pricing/internal/core/domain"
)

// Repository is the secondary port: the price replica, the customer-tier replica, the campaign replica and the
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
	// UpsertUsagePrices replaces the whole set of usage prices of an offering (insert, or replace
	// when at is strictly newer than the stored state: an older or repeated event changes
	// nothing). An empty set clears them.
	UpsertUsagePrices(ctx context.Context, offeringID string, prices []domain.UsagePrice, at time.Time) error
	// RemoveUsagePrices deactivates the usage prices of an offering as of at (it was deleted),
	// keeping a tombstone like RemovePrice.
	RemoveUsagePrices(ctx context.Context, offeringID string, at time.Time) error
	// GetUsagePrice returns the active usage price of the offering for the usage type; found is
	// false when there is none.
	GetUsagePrice(ctx context.Context, offeringID, usageType string) (price domain.UsagePrice, found bool, err error)
	// UpsertCustomerTier stores the tier and the country (the tax region, empty when the customer
	// has none) of a customer (insert, or replace when at is strictly newer than the stored
	// state: an older or repeated event changes nothing).
	UpsertCustomerTier(ctx context.Context, customerID, tier, country string, at time.Time) error
	// GetCustomerTier returns the replicated tier of a customer; found is false when the
	// customer has not been replicated.
	GetCustomerTier(ctx context.Context, customerID string) (tier string, found bool, err error)
	// GetCustomerCountry returns the replicated country of a customer, empty when the customer
	// is not replicated or has none.
	GetCustomerCountry(ctx context.Context, customerID string) (string, error)
	// UpsertCampaign stores a campaign (insert, or replace when campaign.UpdatedAt is strictly
	// newer than the stored state: an older or repeated event changes nothing).
	UpsertCampaign(ctx context.Context, campaign domain.Campaign) error
	// RemoveCampaign deactivates a campaign as of at (it was deleted). The row is kept as a
	// tombstone so an older event cannot bring the campaign back; like UpsertCampaign it only
	// applies when at is strictly newer than the stored state.
	RemoveCampaign(ctx context.Context, campaignID string, at time.Time) error
	// GetCampaigns returns the campaigns that have not been deleted, ordered by id; whether one
	// applies at a given time is up to domain.Campaign.AppliesTo.
	GetCampaigns(ctx context.Context) ([]domain.Campaign, error)
	// SavePendingCart remembers a cart that could not be priced because a replica row is missing,
	// so it can be priced when the row arrives. One record per cart: it replaces an older
	// version and is ignored when a newer one is stored.
	SavePendingCart(ctx context.Context, cart domain.CartSession) error
	// DeletePendingCart forgets the pending cart when its stored version is at most version (it
	// was priced); a newer pending version is kept.
	DeletePendingCart(ctx context.Context, cartID string, version int) error
	// PendingCartsOfCustomer returns the pending carts of a customer.
	PendingCartsOfCustomer(ctx context.Context, customerID string) ([]domain.CartSession, error)
	// PendingCartsWithOfferings returns the pending carts holding at least one of the offerings.
	PendingCartsWithOfferings(ctx context.Context, offeringIDs []string) ([]domain.CartSession, error)
	// PrunePendingCarts deletes the pending carts last written before the cutoff (abandoned carts
	// no replica row ever completed) and returns how many it removed.
	PrunePendingCarts(ctx context.Context, before time.Time) (int64, error)
	// SaveEvents writes outbox events; the outbox worker relays them to the broker.
	SaveEvents(ctx context.Context, events []domain.OutboxEvent) error
}

// CustomerEraser erases one customer from the service's data (docs/architecture/PERSONAL_DATA.md
// s.4): it deletes the customer's tier and pending carts, redacts the audit copies, scrubs the
// outbox rows that name the customer, writes the tombstone and queues the confirmation, all in one
// transaction. It is idempotent: a customer already erased, or unknown, is a success. An error is a
// storage failure and is retried.
type CustomerEraser interface {
	EraseCustomer(ctx context.Context, customerID string) error
}

// SyncCatalogUseCase keeps the price replica current.
type SyncCatalogUseCase interface {
	// SyncOffering replicates the price of an offering (unit price with its tax category, and the
	// one-time fee when it has one) as of price.UpdatedAt (the event's timestamp).
	SyncOffering(ctx context.Context, price domain.ListPrice) error
	// RemoveOffering stops the offering from pricing carts, as of at.
	RemoveOffering(ctx context.Context, offeringID string, at time.Time) error
	// SyncUsagePrices replicates the whole set of usage prices of an offering as of at (an empty
	// set clears them).
	SyncUsagePrices(ctx context.Context, offeringID string, prices []domain.UsagePrice, at time.Time) error
	// RemoveUsagePrices stops a deleted offering from answering usage prices, as of at.
	RemoveUsagePrices(ctx context.Context, offeringID string, at time.Time) error
}

// UsagePriceUseCase answers Rating's question: what a quantity of usage costs.
type UsagePriceUseCase interface {
	// QuoteUsage prices the query for the whole quantity. Errors: domain.ErrInvalidUsageQuery,
	// domain.ErrNoUsagePrice, domain.ErrCustomerNotReplicated, or an infrastructure failure.
	QuoteUsage(ctx context.Context, q domain.UsageQuery) (domain.UsageQuote, error)
}

// SyncCustomerUseCase keeps the customer replica (tier and country) current.
type SyncCustomerUseCase interface {
	SyncCustomerTier(ctx context.Context, customerID, tier, country string, at time.Time) error
}

// SyncCampaignUseCase keeps the campaign replica current.
type SyncCampaignUseCase interface {
	// SyncCampaign replicates a campaign as of campaign.UpdatedAt.
	SyncCampaign(ctx context.Context, campaign domain.Campaign) error
	// RemoveCampaign stops a deleted campaign from discounting carts, as of at.
	RemoveCampaign(ctx context.Context, campaignID string, at time.Time) error
}

// PriceCartUseCase prices a cart and answers with cmd.cart.price.update.
type PriceCartUseCase interface {
	PriceCart(ctx context.Context, session domain.CartSession) error
}

// RepriceUseCase prices the carts left pending for a missing replica row, once it arrives.
type RepriceUseCase interface {
	// RepriceCustomer prices the pending carts of a customer whose tier was just replicated.
	RepriceCustomer(ctx context.Context, customerID string) error
	// RepriceOfferings prices the pending carts holding offerings whose price was just replicated.
	RepriceOfferings(ctx context.Context, offeringIDs []string) error
}
