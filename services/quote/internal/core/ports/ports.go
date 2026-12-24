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
	// GetPricedCart returns the priced cart, or domain.ErrCartNotPriced.
	GetPricedCart(ctx context.Context, cartID string) (domain.PricedCart, error)
	CreateQuote(ctx context.Context, q domain.Quote) error
	// GetQuote returns the quote with the id, or domain.ErrNotFound.
	GetQuote(ctx context.Context, id string) (domain.Quote, error)
	// ListQuotes returns quotes newest first; a non-empty customerID keeps only that customer's.
	ListQuotes(ctx context.Context, customerID string, offset, limit int) ([]domain.Quote, error)
	// MarkAccepted sets a quote that is still approved to accepted at the given time. It does
	// nothing for a quote that is already accepted (or unknown): it is idempotent.
	MarkAccepted(ctx context.Context, id string, at time.Time) error
}

// QuoteUseCase is the primary port.
type QuoteUseCase interface {
	// CartPriced records the cart as Pricing priced it (evt.cart.session.priced).
	CartPriced(ctx context.Context, c domain.PricedCart) error
	// CreateQuote quotes the priced cart: domain.ErrInvalidRequest for a blank cart id,
	// domain.ErrCartNotPriced when the cart is unknown or empty.
	CreateQuote(ctx context.Context, cartID string) (domain.Quote, error)
	GetQuote(ctx context.Context, id string) (domain.Quote, error)
	ListQuotes(ctx context.Context, customerID string, offset, limit int) ([]domain.Quote, error)
	// AcceptQuote accepts the quote. It is idempotent: accepting an accepted quote returns it
	// unchanged. An unaccepted quote past its validity is domain.ErrQuoteExpired.
	AcceptQuote(ctx context.Context, id string) (domain.Quote, error)
	// Now is the clock the use case judges validity by, so the API reports states by the same one.
	Now() time.Time
}
