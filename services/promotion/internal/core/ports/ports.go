// Package ports declares what the promotion use case needs from the outside (storage,
// transactions) and what the HTTP adapter needs from the use case.
package ports

import (
	"context"

	"tmf/services/promotion/internal/core/domain"
)

// ListFilter selects and pages promotions. An empty LifecycleStatus matches everything.
type ListFilter struct {
	LifecycleStatus string
	Offset          int
	Limit           int
}

// PromotionRepository stores promotions with their pattern and actions. A missing promotion is
// reported as domain.ErrNotFound.
type PromotionRepository interface {
	Create(ctx context.Context, p *domain.Promotion) error
	Get(ctx context.Context, id string) (*domain.Promotion, error)
	// GetForUpdate is Get that locks the row until the transaction ends, so a patch applies to the
	// promotion as it is when the lock is won (no lost update).
	GetForUpdate(ctx context.Context, id string) (*domain.Promotion, error)
	// List returns the requested page, newest first, and the number of promotions that match.
	List(ctx context.Context, f ListFilter) ([]*domain.Promotion, int, error)
	// Update replaces every writable field, the pattern and the actions of p.ID.
	Update(ctx context.Context, p *domain.Promotion) error
	Delete(ctx context.Context, id string) error
}

// TransactionManager runs fn in one database transaction, attributed to the user in ctx.
type TransactionManager interface {
	Run(ctx context.Context, fn func(ctx context.Context) error) error
}

// PromotionService is the use case the HTTP adapter calls.
type PromotionService interface {
	Create(ctx context.Context, p domain.Promotion) (*domain.Promotion, error)
	Get(ctx context.Context, id string) (*domain.Promotion, error)
	List(ctx context.Context, f ListFilter) ([]*domain.Promotion, int, error)
	Patch(ctx context.Context, id string, patch domain.Patch) (*domain.Promotion, error)
	Delete(ctx context.Context, id string) error
}
