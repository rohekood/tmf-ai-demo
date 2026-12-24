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
	if q.State != domain.StateApproved {
		return domain.Quote{}, fmt.Errorf("%w: a %s quote cannot be accepted", domain.ErrInvalidTransition, q.State)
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

func (u *quoteUseCase) RejectQuote(ctx context.Context, id string) (domain.Quote, error) {
	return u.close(ctx, id, domain.StateRejected)
}

func (u *quoteUseCase) CancelQuote(ctx context.Context, id string) (domain.Quote, error) {
	return u.close(ctx, id, domain.StateCancelled)
}

// close moves an approved quote to target (rejected or cancelled). Repeating the transition
// returns the quote unchanged; a quote that is in another final state is an invalid transition.
// The write is conditional on the quote still being approved, so when a concurrent request won,
// the reloaded state tells whether it was the same transition.
func (u *quoteUseCase) close(ctx context.Context, id, target string) (domain.Quote, error) {
	q, err := u.GetQuote(ctx, id)
	if err != nil {
		return domain.Quote{}, err
	}
	if q.State == target {
		return q, nil
	}
	if q.State != domain.StateApproved {
		return domain.Quote{}, fmt.Errorf("%w: a %s quote cannot be %s", domain.ErrInvalidTransition, q.State, target)
	}
	if q.EffectiveState(u.now()) == domain.StateCancelled {
		// Past its validity the quote already reads as cancelled: cancelling it again changes
		// nothing, while a rejection came too late.
		if target == domain.StateCancelled {
			return q, nil
		}
		return domain.Quote{}, domain.ErrQuoteExpired
	}
	if err := u.repo.MarkClosed(ctx, id, target, u.now()); err != nil {
		return domain.Quote{}, err
	}
	closed, err := u.repo.GetQuote(ctx, id)
	if err != nil {
		return domain.Quote{}, err
	}
	if closed.State != target {
		return domain.Quote{}, fmt.Errorf("%w: the quote is %s", domain.ErrInvalidTransition, closed.State)
	}
	return closed, nil
}
