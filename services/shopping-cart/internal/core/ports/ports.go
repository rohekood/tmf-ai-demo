package ports

import (
	"context"
	"errors"

	"tmf/services/shopping-cart/internal/core/domain"
)

// ErrCartNotFound is returned (wrapped) by use cases for a command on a cart that does not exist.
// Such a command can never succeed, so it is also marked rabbitmq.Permanent.
var ErrCartNotFound = errors.New("cart not found")

// ErrPriceNotSynced is returned (wrapped) by AddItem for an offering whose price the cart has not
// synced from the catalog yet. It is deliberately not rabbitmq.Permanent: the sync event may still
// be in flight, so the command is retried. A synced price of 0 is a free offering, not this error.
var ErrPriceNotSynced = errors.New("no price synced for offering")

// ErrOfferingNotInSession and ErrOfferingNotEligible are returned (wrapped, and marked
// rabbitmq.Permanent) by AddItem when the qualification session has no such offering, or has it as
// not eligible. Such a command can never succeed.
var (
	ErrOfferingNotInSession = errors.New("offering not found in qualification session")
	ErrOfferingNotEligible  = errors.New("offering is not eligible in this session")
)

// Add-failure reasons carried by evt.cart.item.add_failed (the "reason" field): a closed set the
// UI maps to a message. AddFailedGeneric is the catch-all for a failure with no dedicated reason.
const (
	AddFailedPriceNotSynced       = "PRICE_NOT_SYNCED"
	AddFailedSessionExpired       = "QUALIFICATION_SESSION_EXPIRED"
	AddFailedQualificationFault   = "QUALIFICATION_UNAVAILABLE"
	AddFailedOfferingNotInSession = "OFFERING_NOT_QUALIFIED"
	AddFailedOfferingNotEligible  = "OFFERING_NOT_ELIGIBLE"
	AddFailedGeneric              = "ADD_FAILED"
)

// AddFailure describes a cmd.cart.item.add the cart gave up on (dead-lettered).
type AddFailure struct {
	CartID     string
	OfferingID string
	Quantity   int
	Reason     string // one of the AddFailed* constants
}

// AddFailureReporter tells the user whose cmd.cart.item.add failed after the BFF answered 202. The
// event is addressed by the user id in ctx (the consumed X-User-ID), which the outbox relay
// re-attaches as the event's X-User-ID header; without a user id nobody receives it.
type AddFailureReporter interface {
	ReportAddFailed(ctx context.Context, f AddFailure) error
}

// EventStore records outbox events that belong to no cart write (the relay publishes them).
type EventStore interface {
	SaveEvents(ctx context.Context, events []domain.OutboxEvent) error
}

// Primary Port (Use Cases)
type ManageItemsUseCase interface {
	// AddItem adds an item and records customerID on the cart (when not empty). With external
	// pricing the item is added unpriced and Pricing answers with cmd.cart.price.update.
	AddItem(ctx context.Context, cartID, customerID, offeringID, qualificationSessionID string, qty int) error
	RemoveItem(ctx context.Context, cartID, itemID string) error
}

type SyncCatalogUseCase interface {
	SyncOffering(ctx context.Context, offeringID string, price float64, currency string) error
}

type UpdatePriceUseCase interface {
	UpdatePrice(ctx context.Context, cmd UpdateCartPriceCommand) error
}

type UpdateCartPriceCommand struct {
	CartID     string
	ForVersion int
	Items      []ItemPriceDTO
	Total      float64 // gross: what the customer pays
	Net        float64
	Tax        float64
	TaxRate    float64
	Currency   string
	// OneTime is the total of the one-time fees; nil when no item has one (the cart then has none).
	OneTime *OneTimeTotal
}

// OneTimeTotal is totalPrice.oneTime of cmd.cart.price.update.
type OneTimeTotal struct {
	Total   float64 // gross
	Net     float64
	Tax     float64
	TaxRate float64
}

type ItemPriceDTO struct {
	ItemID     string
	UnitAmount float64
	Currency   string
	// TaxRate is the VAT rate of the recurring unit price (itemPrices[].taxRate); nil when Pricing
	// sent none (unknown, not 0).
	TaxRate *float64
	// OneTime is the item's one-time fee; nil when the offering has none.
	OneTime *OneTimeItemPrice
}

// OneTimeItemPrice is itemPrices[].oneTime of cmd.cart.price.update.
type OneTimeItemPrice struct {
	UnitAmount float64 // net fee of one unit
	TaxRate    float64
	NetAmount  float64 // UnitAmount x quantity
	TaxAmount  float64
}

// Secondary Port (Repository)
type CartRepository interface {
	Get(ctx context.Context, id string) (*domain.Cart, error)
	Save(ctx context.Context, cart *domain.Cart, events []domain.OutboxEvent) error

	// WithCartLock runs fn in a transaction holding a per-cart lock. Get and Save called with
	// the ctx passed to fn join that transaction, making read-modify-write commands atomic
	// across replicas.
	//
	// Calls nest (a nested call joins the transaction). Locks are held until the transaction
	// ends, so a command locking several carts must do so in ascending cart id order: a nested
	// call for a not-yet-held cart whose id is lower than any cart the transaction already
	// holds (even one locked by an earlier nested call that has returned) fails with
	// ErrLockOrder (a permanent error) instead of risking a deadlock between replicas.
	WithCartLock(ctx context.Context, cartID string, fn func(ctx context.Context) error) error

	// Pricing Support
	GetPrice(ctx context.Context, offeringID string) (*domain.ProductPrice, error)
	UpsertPrice(ctx context.Context, price *domain.ProductPrice) error
}
