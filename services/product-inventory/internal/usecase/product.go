// Package usecase implements the Product Inventory use cases.
package usecase

import (
	"context"
	"fmt"
	"log/slog"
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
	err := u.createProducts(ctx, evt.OrderID)
	if err != nil && !domain.Permanent(err) {
		// Record the order before the failure is returned: after the consumer's retries the event
		// is dead-lettered, and the reconciler is then the only thing that still knows the order.
		u.markPending(ctx, evt.OrderID, evt.SagaID, err)
	}
	return err
}

// createProducts reads the order and creates its products (idempotent per order item), then
// forgets the order's pending record, if any.
func (u *productUseCase) createProducts(ctx context.Context, orderID string) error {
	order, err := u.orders.GetOrder(ctx, orderID)
	if err != nil {
		return fmt.Errorf("read order %s: %w", orderID, err)
	}
	products, err := domain.ProductsOf(order, u.now())
	if err != nil {
		return err
	}
	if err := u.repo.CreateProducts(ctx, products); err != nil {
		return err
	}
	return u.repo.DeletePendingOrder(ctx, orderID)
}

func (u *productUseCase) markPending(ctx context.Context, orderID, sagaID string, cause error) {
	if err := u.repo.AddPendingOrder(ctx, orderID, sagaID, cause.Error()); err != nil {
		slog.Error("recording a pending order failed", "orderId", orderID, "error", err)
	}
}

func (u *productUseCase) ReconcilePending(ctx context.Context, limit int) (int, error) {
	pending, err := u.repo.ListPendingOrders(ctx, limit)
	if err != nil {
		return 0, err
	}
	recovered := 0
	for _, p := range pending {
		err := u.createProducts(ctx, p.OrderID)
		switch {
		case err == nil:
			recovered++
			slog.Info("reconciled the products of a completed order", "orderId", p.OrderID)
		case domain.Permanent(err):
			// It can never succeed: stop retrying it (the failure stays in the log).
			slog.Error("dropping a pending order that can never be processed", "orderId", p.OrderID, "error", err)
			if delErr := u.repo.DeletePendingOrder(ctx, p.OrderID); delErr != nil {
				slog.Error("dropping a pending order failed", "orderId", p.OrderID, "error", delErr)
			}
		default:
			slog.Warn("pending order still failing", "orderId", p.OrderID, "error", err)
			u.markPending(ctx, p.OrderID, p.SagaID, err)
		}
	}
	return recovered, nil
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
