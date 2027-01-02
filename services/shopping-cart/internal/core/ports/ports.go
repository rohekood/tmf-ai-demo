package ports

import (
	"context"
	"errors"
	"fmt"
	"strings"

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
	AddFailedConfigInvalid        = "CONFIGURATION_INVALID"
	AddFailedConfiguratorDown     = "CONFIGURATOR_UNAVAILABLE"
	AddFailedGeneric              = "ADD_FAILED"
)

// ErrConfigurationInvalid is matched (errors.Is) by the ConfigurationInvalidError AddItem returns,
// marked rabbitmq.Permanent, when the Product Configurator refuses the cart's lines with the new
// one added. ErrConfiguratorUnavailable is returned (wrapped) when the configurator gave no
// verdict (transport error, timeout, 5xx, an answer that is not a verdict): the add fails closed,
// never as if the configuration were valid.
var (
	ErrConfigurationInvalid    = errors.New("configuration refused by the product configurator")
	ErrConfiguratorUnavailable = errors.New("product configurator gave no verdict")
)

// ConfigurationViolation is one reason the configurator refused a configuration.
type ConfigurationViolation struct {
	Code    string
	Message string // user-readable, as the configurator wrote it
}

// ConfigurationInvalidError carries the violations of a refused configuration.
type ConfigurationInvalidError struct {
	Violations []ConfigurationViolation
}

func (e *ConfigurationInvalidError) Error() string {
	return fmt.Sprintf("%v: %s", ErrConfigurationInvalid, e.Messages())
}

// Is makes errors.Is(err, ErrConfigurationInvalid) true.
func (e *ConfigurationInvalidError) Is(target error) bool { return target == ErrConfigurationInvalid }

// Messages joins the violation messages into one user-readable text.
func (e *ConfigurationInvalidError) Messages() string {
	msgs := make([]string, 0, len(e.Violations))
	for _, v := range e.Violations {
		msgs = append(msgs, v.Message)
	}
	return strings.Join(msgs, " ")
}

// ConfigurationLine is one line of the configuration to check: an offering and its quantity.
type ConfigurationLine struct {
	OfferingID string
	Quantity   int
}

// ConfigurationChecker asks the Product Configurator whether the lines may be bought together.
// It returns nil for a valid configuration, a *ConfigurationInvalidError for a refused one and an
// error wrapping ErrConfiguratorUnavailable when there is no verdict.
type ConfigurationChecker interface {
	Check(ctx context.Context, lines []ConfigurationLine) error
}

// AddFailure describes a cmd.cart.item.add the cart gave up on (dead-lettered).
type AddFailure struct {
	CartID     string
	OfferingID string
	Quantity   int
	Reason     string // one of the AddFailed* constants
	// Detail is a user-readable text that replaces the reason's standard message (the
	// configurator's violation messages); empty uses the standard one.
	Detail string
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
	// Discounts are itemPrices[].discounts: the named tier discount and campaigns that explain
	// UnitAmount (amount negative, per unit); empty when none.
	Discounts []DiscountDTO
}

// DiscountDTO is one entry of itemPrices[].discounts of cmd.cart.price.update.
type DiscountDTO struct {
	Name   string
	Amount float64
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

// CustomerEraser erases one customer from the service's data (docs/architecture/PERSONAL_DATA.md
// s.4): it deletes the customer's carts and their items, redacts the audit copies, scrubs the outbox
// rows that name the customer, writes the tombstone and queues the confirmation, all in one
// transaction. It is idempotent: a customer already erased, or unknown, is a success. An error is a
// storage failure and is retried.
type CustomerEraser interface {
	EraseCustomer(ctx context.Context, customerID string) error
}
