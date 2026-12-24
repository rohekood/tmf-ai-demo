// Package usecase implements the Quote use cases.
package usecase

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"tmf/services/quote/internal/core/domain"
	"tmf/services/quote/internal/core/ports"
)

type quoteUseCase struct {
	repo     ports.Repository
	validity time.Duration
	now      func() time.Time
}

// NewQuoteUseCase returns the quote use case: quotes it creates are valid for validity.
func NewQuoteUseCase(repo ports.Repository, validity time.Duration) ports.QuoteUseCase {
	return &quoteUseCase{repo: repo, validity: validity, now: time.Now}
}

func (u *quoteUseCase) Now() time.Time { return u.now() }

func (u *quoteUseCase) CartPriced(ctx context.Context, c domain.PricedCart) error {
	return u.repo.UpsertPricedCart(ctx, c)
}

func (u *quoteUseCase) CartUpdated(ctx context.Context, cartID string, version int) error {
	return u.repo.UpsertCartVersion(ctx, cartID, version)
}

func (u *quoteUseCase) CreateQuote(ctx context.Context, cartID string) (domain.Quote, error) {
	if strings.TrimSpace(cartID) == "" {
		return domain.Quote{}, domain.ErrInvalidRequest
	}
	cart, err := u.repo.GetPricedCart(ctx, cartID)
	if err != nil {
		return domain.Quote{}, err
	}
	// The cart changed since Pricing priced it: its prices are stale until Pricing answers.
	latest, err := u.repo.LatestCartVersion(ctx, cartID)
	if err != nil {
		return domain.Quote{}, err
	}
	if latest > cart.Version {
		return domain.Quote{}, fmt.Errorf("%w: cart %s is at version %d, priced for %d", domain.ErrCartPricingPending, cartID, latest, cart.Version)
	}
	q, err := domain.NewQuote(uuid.NewString(), cart, u.now(), u.validity)
	if err != nil {
		return domain.Quote{}, err
	}
	if err := u.repo.CreateQuote(ctx, q); err != nil {
		return domain.Quote{}, err
	}
	return q, nil
}

func (u *quoteUseCase) GetQuote(ctx context.Context, id string) (domain.Quote, error) {
	if _, err := uuid.Parse(id); err != nil {
		return domain.Quote{}, domain.ErrNotFound
	}
	return u.repo.GetQuote(ctx, id)
}

func (u *quoteUseCase) ListQuotes(ctx context.Context, customerID string, offset, limit int) ([]domain.Quote, error) {
	return u.repo.ListQuotes(ctx, customerID, offset, limit)
}

func (u *quoteUseCase) AcceptQuote(ctx context.Context, id string) (domain.Quote, error) {
	q, err := u.GetQuote(ctx, id)
	if err != nil {
		return domain.Quote{}, err
	}
	now := u.now()
	if q.State == domain.StateAccepted {
		return q, nil
	}
	if q.EffectiveState(now) == domain.StateCancelled {
		return domain.Quote{}, domain.ErrQuoteExpired
	}
	accepted := func(aq domain.Quote) domain.OutboxEvent {
		return domain.AcceptedEvent(uuid.NewString(), aq, now)
	}
	if err := u.repo.MarkAccepted(ctx, id, now, accepted); err != nil {
		return domain.Quote{}, err
	}
	// Reload: a concurrent accept may have won, and its acceptance time is the one kept.
	return u.repo.GetQuote(ctx, id)
}
