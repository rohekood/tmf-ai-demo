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
	// pendingTTL is how long a pending order is retried before it is dropped (0: forever).
	pendingTTL time.Duration
}

// NewProductUseCase returns the product use case over its repository and order source. A pending
// order still failing pendingTTL after its first failure is logged and dropped (0 keeps it
// forever).
func NewProductUseCase(repo ports.Repository, orders ports.OrderSource, pendingTTL time.Duration) ports.ProductUseCase {
	return &productUseCase{repo: repo, orders: orders, now: time.Now, pendingTTL: pendingTTL}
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
		if u.pendingTTL > 0 && u.now().Sub(p.CreatedAt) > u.pendingTTL {
			slog.Error("dropping a pending order that kept failing past its TTL: its products were never created",
				"orderId", p.OrderID, "sagaId", p.SagaID, "pendingSince", p.CreatedAt, "ttl", u.pendingTTL, "lastError", p.LastError)
			u.forget(ctx, p.OrderID)
			continue
		}
		err := u.createProducts(ctx, p.OrderID)
		switch {
		case err == nil:
			recovered++
			slog.Info("reconciled the products of a completed order", "orderId", p.OrderID)
		case domain.Permanent(err):
			// It can never succeed: stop retrying it (the failure stays in the log).
			slog.Error("dropping a pending order that can never be processed", "orderId", p.OrderID, "error", err)
			u.forget(ctx, p.OrderID)
		default:
			slog.Warn("pending order still failing", "orderId", p.OrderID, "error", err)
			u.markPending(ctx, p.OrderID, p.SagaID, err)
		}
	}
	return recovered, nil
}

func (u *productUseCase) forget(ctx context.Context, orderID string) {
	if err := u.repo.DeletePendingOrder(ctx, orderID); err != nil {
		slog.Error("dropping a pending order failed", "orderId", orderID, "error", err)
	}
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
