// Package usecase implements the promotion service's operations on Promotions.
package usecase

import (
	"context"
	"time"

	"github.com/google/uuid"

	"tmf/services/promotion/internal/core/domain"
	"tmf/services/promotion/internal/core/ports"
)

// PromotionUseCase creates, reads, patches, lists and deletes Promotions. Every write runs in one
// transaction.
type PromotionUseCase struct {
	repo  ports.PromotionRepository
	tm    ports.TransactionManager
	now   func() time.Time
	newID func() string
}

// Option adjusts a PromotionUseCase; tests use them to fix the clock and the ids.
type Option func(*PromotionUseCase)

// WithClock replaces the clock that stamps lastUpdate.
func WithClock(now func() time.Time) Option { return func(u *PromotionUseCase) { u.now = now } }

// WithIDGenerator replaces the generator of new promotion ids (random UUIDs by default).
func WithIDGenerator(f func() string) Option { return func(u *PromotionUseCase) { u.newID = f } }

var _ ports.PromotionService = (*PromotionUseCase)(nil)

// NewPromotionUseCase returns the use case over repo, writing through tm.
func NewPromotionUseCase(repo ports.PromotionRepository, tm ports.TransactionManager, opts ...Option) *PromotionUseCase {
	u := &PromotionUseCase{repo: repo, tm: tm, now: time.Now, newID: uuid.NewString}
	for _, o := range opts {
		o(u)
	}
	return u
}

// stamp is the time of a change: UTC at the microsecond precision the database keeps, so the
// lastUpdate a client reads is the one stored.
func (u *PromotionUseCase) stamp() time.Time { return u.now().UTC().Truncate(time.Microsecond) }

// Create stores a new promotion. The id is always assigned here (TMF treats it as read-only), so a
// client-supplied one is ignored.
func (u *PromotionUseCase) Create(ctx context.Context, p domain.Promotion) (*domain.Promotion, error) {
	p.ApplyDefaults()
	p.ID = u.newID()
	p.LastUpdate = u.stamp()
	if err := p.Validate(); err != nil {
		return nil, err
	}
	if err := u.tm.Run(ctx, func(ctx context.Context) error { return u.repo.Create(ctx, &p) }); err != nil {
		return nil, err
	}
	return &p, nil
}

// Get returns one promotion.
func (u *PromotionUseCase) Get(ctx context.Context, id string) (*domain.Promotion, error) {
	return u.repo.Get(ctx, id)
}

// List returns one page of the promotions that match f and the number that match.
func (u *PromotionUseCase) List(ctx context.Context, f ports.ListFilter) ([]*domain.Promotion, int, error) {
	return u.repo.List(ctx, f)
}

// Patch applies a merge patch; the result must be a valid promotion.
func (u *PromotionUseCase) Patch(ctx context.Context, id string, patch domain.Patch) (*domain.Promotion, error) {
	var updated domain.Promotion
	err := u.tm.Run(ctx, func(ctx context.Context) error {
		current, err := u.repo.GetForUpdate(ctx, id)
		if err != nil {
			return err
		}
		if updated, err = current.Apply(patch); err != nil {
			return err
		}
		updated.LastUpdate = u.stamp()
		if err := updated.Validate(); err != nil {
			return err
		}
		return u.repo.Update(ctx, &updated)
	})
	if err != nil {
		return nil, err
	}
	return &updated, nil
}

// Delete removes a promotion with its pattern and actions.
func (u *PromotionUseCase) Delete(ctx context.Context, id string) error {
	return u.tm.Run(ctx, func(ctx context.Context) error { return u.repo.Delete(ctx, id) })
}
