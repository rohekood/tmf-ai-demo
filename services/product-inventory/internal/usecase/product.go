// Package usecase implements the Product Inventory use cases.
package usecase

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"tmf/services/product-inventory/internal/core/domain"
	"tmf/services/product-inventory/internal/core/ports"
)

type productUseCase struct {
	repo   ports.Repository
	orders ports.OrderSource
	now    func() time.Time
}

// NewProductUseCase returns the product use case over its repository and order source.
func NewProductUseCase(repo ports.Repository, orders ports.OrderSource) ports.ProductUseCase {
	return &productUseCase{repo: repo, orders: orders, now: time.Now}
}

func (u *productUseCase) OrderCompleted(ctx context.Context, evt domain.OrderCompletedEvent) error {
	if evt.Status != domain.SagaCompleted {
		return nil
	}
	if err := evt.Validate(); err != nil {
		return err
	}
	order, err := u.orders.GetOrder(ctx, evt.OrderID)
	if err != nil {
		return fmt.Errorf("read order %s: %w", evt.OrderID, err)
	}
	products, err := domain.ProductsOf(order, u.now())
	if err != nil {
		return err
	}
	return u.repo.CreateProducts(ctx, products)
}

func (u *productUseCase) GetProduct(ctx context.Context, id string) (domain.Product, error) {
	if _, err := uuid.Parse(id); err != nil {
		return domain.Product{}, domain.ErrNotFound
	}
	return u.repo.GetProduct(ctx, id)
}

func (u *productUseCase) ListProducts(ctx context.Context, customerID string, offset, limit int) ([]domain.Product, error) {
	return u.repo.ListProducts(ctx, customerID, offset, limit)
}
