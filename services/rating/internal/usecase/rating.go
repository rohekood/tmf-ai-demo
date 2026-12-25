// Package usecase implements the Rating use cases.
package usecase

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"tmf/services/rating/internal/core/domain"
	"tmf/services/rating/internal/core/ports"
)

// Service implements ports.Rating.
type Service struct {
	repo ports.Repository
	tm   ports.TransactionManager
	now  func() time.Time
}

// New returns the service over its repository and transaction manager.
func New(repo ports.Repository, tm ports.TransactionManager) *Service {
	return &Service{repo: repo, tm: tm, now: time.Now}
}

var _ ports.Rating = (*Service)(nil)

// RateOrder rates the completed order and stores its charges in one transaction. Storing is
// idempotent per (order, item, type) by a database unique key, so a redelivery, a duplicate event
// or a second replica inserts nothing more; a retry after a failure completes the rest.
func (s *Service) RateOrder(ctx context.Context, e domain.OrderEvent) error {
	if err := e.Validate(); err != nil {
		return err
	}
	if e.CustomerID == "" {
		slog.WarnContext(ctx, "order completed event without a customerId: nothing rated", "orderId", e.OrderID)
		return nil
	}
	charges, err := domain.Rate(e, s.now())
	if err != nil {
		return err
	}
	if len(charges) == 0 {
		slog.InfoContext(ctx, "order has nothing to charge", "orderId", e.OrderID)
		return nil
	}
	var inserted int64
	if err := s.tm.Run(ctx, func(ctx context.Context) (err error) {
		inserted, err = s.repo.CreateCharges(ctx, charges)
		return err
	}); err != nil {
		return err
	}
	slog.InfoContext(ctx, "order rated", "orderId", e.OrderID, "customerId", e.CustomerID,
		"charges", len(charges), "created", inserted)
	return nil
}

func (s *Service) GetCharge(ctx context.Context, id string) (domain.Charge, error) {
	if _, err := uuid.Parse(id); err != nil {
		return domain.Charge{}, domain.ErrNotFound
	}
	return s.repo.GetCharge(ctx, id)
}

func (s *Service) ListCharges(ctx context.Context, customerID string, offset, limit int) ([]domain.Charge, int64, error) {
	if !domain.ValidCustomerID(customerID) {
		return nil, 0, domain.ErrInvalidRequest
	}
	return s.repo.ListCharges(ctx, customerID, offset, limit)
}
