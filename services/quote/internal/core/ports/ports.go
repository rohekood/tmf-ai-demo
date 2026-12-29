// Package ports declares what the use cases need from the outside: the quote repository.
package ports

import (
	"context"
	"time"

	"tmf/services/quote/internal/core/domain"
)

// Repository is the secondary port: the priced-cart replica and the stored quotes.
type Repository interface {
	// UpsertPricedCart stores the priced cart unless a row with a newer version exists.
	UpsertPricedCart(ctx context.Context, c domain.PricedCart) error
	// UpsertCartVersion records that the cart reached the version (evt.cart.session.updated); a
	// lower version than the stored one changes nothing.
	UpsertCartVersion(ctx context.Context, cartID string, version int) error
	// LatestCartVersion is the highest cart version announced for the cart, 0 when none was.
	LatestCartVersion(ctx context.Context, cartID string) (int, error)
	// PruneCartReplicas deletes the priced-cart and cart-version rows last written before the
	// cutoff (closed or abandoned carts) and returns how many rows it removed.
	PruneCartReplicas(ctx context.Context, before time.Time) (int64, error)
	// GetPricedCart returns the priced cart, or domain.ErrCartNotPriced.
	GetPricedCart(ctx context.Context, cartID string) (domain.PricedCart, error)
	CreateQuote(ctx context.Context, q domain.Quote) error
	// GetQuote returns the quote with the id, or domain.ErrNotFound.
	GetQuote(ctx context.Context, id string) (domain.Quote, error)
	// ListQuotes returns quotes newest first; a non-empty customerID keeps only that customer's.
	ListQuotes(ctx context.Context, customerID string, offset, limit int) ([]domain.Quote, error)
	// MarkAccepted sets a quote that is still approved to accepted at the given time and, in the
	// same transaction, queues the outbox event built by accepted from the accepted quote. It
	// does nothing (and queues nothing) for a quote that is already accepted or unknown: it is
	// idempotent, and exactly one caller queues the event.
	MarkAccepted(ctx context.Context, id string, at time.Time, accepted func(domain.Quote) domain.OutboxEvent) error
	// MarkClosed sets a quote that is still approved to state (StateRejected or StateCancelled) at
	// the given time. It does nothing for a quote in any other state or unknown: the caller reads
	// the quote back to see whether its transition won.
	MarkClosed(ctx context.Context, id, state string, at time.Time) error
	// PruneOutbox deletes the PUBLISHED outbox rows created before the cutoff and returns how many
	// it removed; PENDING rows are never deleted.
	PruneOutbox(ctx context.Context, before time.Time) (int64, error)
}

// CustomerEraser erases one customer from the service's data (docs/architecture/PERSONAL_DATA.md
// s.4): it deletes the customer's unaccepted quotes and priced carts, anonymises the accepted quotes
// (legal records, kept for their period), redacts the audit copies, scrubs the outbox rows that name
// the customer, writes the tombstone and queues the confirmation, all in one transaction. It is
// idempotent: a customer already erased, or unknown, is a success. An error is a storage failure and
// is retried.
type CustomerEraser interface {
	EraseCustomer(ctx context.Context, customerID string) error
}

// QuoteUseCase is the primary port.
type QuoteUseCase interface {
	// CartPriced records the cart as Pricing priced it (evt.cart.session.priced).
	CartPriced(ctx context.Context, c domain.PricedCart) error
	// CartUpdated records the version a cart reached (evt.cart.session.updated).
	CartUpdated(ctx context.Context, cartID string, version int) error
	// CreateQuote quotes the priced cart: domain.ErrInvalidRequest for a blank cart id,
	// domain.ErrCartNotPriced when the cart is unknown or empty, domain.ErrCartPricingPending
	// when the cart changed after the version Pricing priced.
	CreateQuote(ctx context.Context, cartID string) (domain.Quote, error)
	GetQuote(ctx context.Context, id string) (domain.Quote, error)
	ListQuotes(ctx context.Context, customerID string, offset, limit int) ([]domain.Quote, error)
	// AcceptQuote accepts the quote. It is idempotent: accepting an accepted quote returns it
	// unchanged. An approved quote past its validity is domain.ErrQuoteExpired; a rejected or cancelled one is
	// domain.ErrInvalidTransition.
	AcceptQuote(ctx context.Context, id string) (domain.Quote, error)
	// RejectQuote rejects an approved quote. It is idempotent (a rejected quote is returned
	// unchanged); a quote in any other state is domain.ErrInvalidTransition, an approved one past
	// its validity domain.ErrQuoteExpired.
	RejectQuote(ctx context.Context, id string) (domain.Quote, error)
	// CancelQuote cancels an approved quote on the customer's behalf. It is idempotent (a
	// cancelled quote, stored or by expiry, is returned unchanged); an accepted or rejected quote
	// is domain.ErrInvalidTransition.
	CancelQuote(ctx context.Context, id string) (domain.Quote, error)
	// Now is the clock the use case judges validity by, so the API reports states by the same one.
	Now() time.Time
}
