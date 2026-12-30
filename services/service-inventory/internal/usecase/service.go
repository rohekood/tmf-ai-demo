// Package usecase implements the Service Inventory use cases.
package usecase

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"tmf/services/service-inventory/internal/core/domain"
	"tmf/services/service-inventory/internal/core/ports"
)

type serviceUseCase struct {
	repo ports.Repository
	now  func() time.Time
}

// NewServiceUseCase returns the service use case over its repository.
func NewServiceUseCase(repo ports.Repository) ports.ServiceUseCase {
	return &serviceUseCase{repo: repo, now: time.Now}
}

func (u *serviceUseCase) ServiceOrderStateChanged(ctx context.Context, evt domain.ServiceOrderEvent) error {
	if !evt.Completed() {
		return nil
	}
	if err := evt.Validate(); err != nil {
		return err
	}
	services, err := domain.ServicesOf(evt, u.now())
	if err != nil {
		return err
	}
	targets, err := domain.TerminationsOf(evt)
	if err != nil {
		return err
	}
	logSkipped(ctx, evt)
	if len(services) == 0 {
		slog.InfoContext(ctx, "completed service order creates no service", "serviceOrderId", evt.ServiceOrderID,
			"productOrderId", evt.ProductOrderID, "items", len(evt.Items), "terminating", len(targets))
	}
	if len(targets) > 0 {
		n, err := u.repo.TerminateServices(ctx, targets, u.now())
		if err != nil {
			return err
		}
		slog.InfoContext(ctx, "service order of delete items completed: services terminated", "serviceOrderId", evt.ServiceOrderID,
			"productOrderId", evt.ProductOrderID, "terminated", n)
	}
	return u.repo.CreateServices(ctx, services)
}

func (u *serviceUseCase) ProductOrderCancelled(ctx context.Context, evt domain.ProductOrderCancelledEvent) error {
	if !evt.Cancelled() {
		return nil
	}
	if err := evt.Validate(); err != nil {
		return err
	}
	n, err := u.repo.TerminateForProductOrder(ctx, evt.OrderID, u.now())
	if err != nil {
		return err
	}
	slog.InfoContext(ctx, "product order cancelled: services terminated", "orderId", evt.OrderID, "terminated", n)
	return nil
}

func (u *serviceUseCase) GetService(ctx context.Context, id string) (domain.Service, error) {
	if _, err := uuid.Parse(id); err != nil {
		return domain.Service{}, domain.ErrNotFound
	}
	return u.repo.GetService(ctx, id)
}

func (u *serviceUseCase) ListServices(ctx context.Context, f domain.Filter, offset, limit int) ([]domain.Service, int, error) {
	return u.repo.ListServices(ctx, f, offset, limit)
}

// logSkipped logs each item that is neither an add (creates a service) nor a delete (terminates
// one), the actions the order can carry today (modify is a follow-up). Without it an operator cannot
// tell why a completed order has no service. Ids only, no personal data.
func logSkipped(ctx context.Context, evt domain.ServiceOrderEvent) {
	for _, it := range evt.Items {
		if it.Action == domain.ActionAdd || it.Action == domain.ActionDelete {
			continue
		}
		slog.InfoContext(ctx, "service order item skipped: its action creates or terminates no service",
			"serviceOrderId", evt.ServiceOrderID, "itemId", it.ID, "action", it.Action)
	}
}
