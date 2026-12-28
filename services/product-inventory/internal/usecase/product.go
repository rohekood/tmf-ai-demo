// Package usecase implements the Product Inventory use cases.
package usecase

import (
	"context"
	"time"

	"github.com/google/uuid"

	"tmf/services/product-inventory/internal/core/domain"
	"tmf/services/product-inventory/internal/core/ports"
)

type productUseCase struct {
	repo ports.Repository
	now  func() time.Time
}

// NewProductUseCase returns the product use case over its repository.
func NewProductUseCase(repo ports.Repository) ports.ProductUseCase {
	return &productUseCase{repo: repo, now: time.Now}
}

func (u *productUseCase) OrderCompleted(ctx context.Context, evt domain.OrderCompletedEvent) error {
	if err := evt.Validate(); err != nil {
		return err
	}
	products, err := domain.ProductsOf(evt, u.now())
	if err != nil {
		return err
	}
	return u.repo.CreateProducts(ctx, products)
}

func (u *productUseCase) TerminationRequested(ctx context.Context, evt domain.TerminationRequestedEvent) error {
	t, err := evt.Terminations()
	if err != nil {
		return err
	}
	return u.repo.TerminateProducts(ctx, t.CustomerID, t.ProductIDs, t.Date)
}

func (u *productUseCase) GetProduct(ctx context.Context, id string) (domain.Product, error) {
	if _, err := uuid.Parse(id); err != nil {
		return domain.Product{}, domain.ErrNotFound
	}
	return u.repo.GetProduct(ctx, id)
}

func (u *productUseCase) ListProducts(ctx context.Context, customerID string, offset, limit int) ([]domain.Product, int, error) {
	return u.repo.ListProducts(ctx, customerID, offset, limit)
}
