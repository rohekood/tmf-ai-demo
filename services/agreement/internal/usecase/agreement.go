// Package usecase implements the Agreement use cases.
package usecase

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"tmf/services/agreement/internal/core/domain"
	"tmf/services/agreement/internal/core/ports"
)

type agreementUseCase struct {
	repo   ports.Repository
	orders ports.OrderSource
	now    func() time.Time
	// pendingTTL is how long a pending order is retried before it is dropped (0: forever).
	pendingTTL time.Duration
	// validity is how long a new agreement can be signed or declined.
	validity time.Duration
}

// NewAgreementUseCase returns the agreement use case over its repository and order source. A new
// agreement is valid for validity. A pending order still failing pendingTTL after its first
// failure is logged and dropped (0 keeps it forever).
func NewAgreementUseCase(repo ports.Repository, orders ports.OrderSource, pendingTTL, validity time.Duration) ports.AgreementUseCase {
	return &agreementUseCase{repo: repo, orders: orders, now: time.Now, pendingTTL: pendingTTL, validity: validity}
}

func (u *agreementUseCase) OrderCompleted(ctx context.Context, evt domain.OrderCompletedEvent) error {
	if evt.Status != domain.SagaCompleted {
		return nil
	}
	if err := evt.Validate(); err != nil {
		return err
	}
	err := u.createAgreement(ctx, evt.OrderID)
	if err != nil && !domain.Permanent(err) {
		// Record the order before the failure is returned: after the consumer's retries the event
		// is dead-lettered, and the reconciler is then the only thing that still knows the order.
		u.markPending(ctx, evt.OrderID, evt.SagaID, err)
	}
	return err
}

// createAgreement reads the order and creates its agreement (idempotent per order), then
// forgets the order's pending record, if any.
func (u *agreementUseCase) createAgreement(ctx context.Context, orderID string) error {
	order, err := u.orders.GetOrder(ctx, orderID)
	if err != nil {
		return fmt.Errorf("read order %s: %w", orderID, err)
	}
	agreement, err := domain.AgreementOf(order, u.now(), u.validity)
	if err != nil {
		return err
	}
	if err := u.repo.CreateAgreement(ctx, agreement); err != nil {
		return err
	}
	return u.repo.DeletePendingOrder(ctx, orderID)
}

func (u *agreementUseCase) markPending(ctx context.Context, orderID, sagaID string, cause error) {
	if err := u.repo.AddPendingOrder(ctx, orderID, sagaID, cause.Error()); err != nil {
		slog.Error("recording a pending order failed", "orderId", orderID, "error", err)
	}
}

func (u *agreementUseCase) ReconcilePending(ctx context.Context, limit int) (int, error) {
	pending, err := u.repo.ListPendingOrders(ctx, limit)
	if err != nil {
		return 0, err
	}
	recovered := 0
	for _, p := range pending {
		if u.pendingTTL > 0 && u.now().Sub(p.CreatedAt) > u.pendingTTL {
			slog.Error("dropping a pending order that kept failing past its TTL: its agreement was never created",
				"orderId", p.OrderID, "sagaId", p.SagaID, "pendingSince", p.CreatedAt, "ttl", u.pendingTTL, "lastError", p.LastError)
			u.forget(ctx, p.OrderID)
			continue
		}
		err := u.createAgreement(ctx, p.OrderID)
		switch {
		case err == nil:
			recovered++
			slog.Info("reconciled the agreement of a completed order", "orderId", p.OrderID)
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

func (u *agreementUseCase) forget(ctx context.Context, orderID string) {
	if err := u.repo.DeletePendingOrder(ctx, orderID); err != nil {
		slog.Error("dropping a pending order failed", "orderId", orderID, "error", err)
	}
}

func (u *agreementUseCase) GetAgreement(ctx context.Context, id string) (domain.Agreement, error) {
	if _, err := uuid.Parse(id); err != nil {
		return domain.Agreement{}, domain.ErrNotFound
	}
	return u.repo.GetAgreement(ctx, id)
}

func (u *agreementUseCase) ListAgreements(ctx context.Context, f ports.Filter, offset, limit int) ([]domain.Agreement, error) {
	return u.repo.ListAgreements(ctx, f, offset, limit)
}

func (u *agreementUseCase) SignAgreement(ctx context.Context, id, state, representation string) (domain.Agreement, error) {
	a, err := u.GetAgreement(ctx, id)
	if err != nil {
		return domain.Agreement{}, err
	}
	signed, changed, err := a.Sign(state, representation, u.now())
	if err != nil || !changed {
		return signed, err
	}
	if err := u.repo.SaveSignature(ctx, signed, a.SignatureState); err != nil {
		return domain.Agreement{}, err
	}
	return signed, nil
}
