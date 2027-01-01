// Package usecase implements the Rating use cases.
package usecase

import (
	"context"
	"errors"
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
	pub  ports.EventPublisher
	// pricer prices usage; nil when the service has no Pricing configured (usage is then refused).
	pricer ports.UsagePricer
	now    func() time.Time
}

// New returns the service over its repository, transaction manager and event publisher. pricer
// prices usage and may be nil: usage rating is then refused with domain.ErrUsageDisabled.
func New(repo ports.Repository, tm ports.TransactionManager, pricer ports.UsagePricer, pub ports.EventPublisher) *Service {
	return &Service{repo: repo, tm: tm, pricer: pricer, pub: pub, now: time.Now}
}

var _ ports.Rating = (*Service)(nil)

// RateOrder rates the completed order and stores its charges in one transaction. Storing is
// idempotent per (order, item, type) by a database unique key, so a redelivery, a duplicate event
// or a second replica inserts nothing more; a retry after a failure completes the rest. Each
// charge it inserts is announced (evt.billing.charge.created) in the same transaction through the
// outbox, a skipped one is not, so an announcement is never lost nor repeated by a redelivery.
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
	var inserted []domain.Charge
	if err := s.tm.Run(ctx, func(ctx context.Context) (err error) {
		if inserted, err = s.repo.CreateCharges(ctx, charges); err != nil {
			return err
		}
		for _, c := range inserted {
			if err := s.pub.PublishChargeCreated(ctx, c); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	slog.InfoContext(ctx, "order rated", "orderId", e.OrderID, "customerId", e.CustomerID,
		"charges", len(charges), "created", len(inserted))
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

// RateUsage rates a usage record into a usage charge. Pricing prices it (the whole quantity: net,
// tax rate and tax); Rating stores the answer. Storing is idempotent per usage id by a database
// unique key: a record that is rated already answers its stored charge without asking Pricing
// again (the first price stays), and a second replica racing on the same id inserts nothing. The
// same id with other content is domain.ErrUsageConflict. A usage priced at zero is stored as a zero charge, so a redelivery and a reused id are
// recognised as for any other usage.
// Nothing is stored when Pricing fails, so the source can resend.
func (s *Service) RateUsage(ctx context.Context, u domain.UsageRecord) (ports.UsageResult, error) {
	if s.pricer == nil {
		return ports.UsageResult{}, domain.ErrUsageDisabled
	}
	if err := u.Validate(); err != nil {
		return ports.UsageResult{}, err
	}
	if c, err := s.repo.GetUsageCharge(ctx, u.ID); err == nil {
		return s.rated(u, c)
	} else if !errors.Is(err, domain.ErrNotFound) {
		return ports.UsageResult{}, err
	}
	answer, err := s.pricer.PriceUsage(ctx, domain.UsagePriceQuery{
		CustomerID: u.CustomerID, OfferingID: u.OfferingID, UsageType: u.Type, Quantity: u.Quantity, Date: u.Date,
	})
	if err != nil {
		return ports.UsageResult{}, err
	}
	c, err := domain.RateUsage(u, answer, s.now())
	if err != nil {
		return ports.UsageResult{}, err
	}
	var inserted bool
	if err := s.tm.Run(ctx, func(ctx context.Context) (err error) {
		if inserted, err = s.repo.CreateUsageCharge(ctx, c); err != nil || !inserted || c.Free() {
			return err
		}
		// Free usage is stored but never announced: there is nothing to bill, and the read API
		// hides it too.
		return s.pub.PublishChargeCreated(ctx, c)
	}); err != nil {
		return ports.UsageResult{}, err
	}
	if inserted {
		slog.InfoContext(ctx, "usage rated", "usageId", u.ID, "customerId", u.CustomerID, "usageType", u.Type, "free", c.Free())
		return ports.UsageResult{Charge: c, Created: true, Free: c.Free()}, nil
	}
	// Another delivery stored it between the lookup and the insert.
	stored, err := s.repo.GetUsageCharge(ctx, u.ID)
	if err != nil {
		return ports.UsageResult{}, err
	}
	return s.rated(u, stored)
}

// rated answers the stored charge of a record that was rated before, or the conflict.
func (s *Service) rated(u domain.UsageRecord, stored domain.Charge) (ports.UsageResult, error) {
	if !u.Same(stored) {
		return ports.UsageResult{}, domain.ErrUsageConflict
	}
	return ports.UsageResult{Charge: stored, Free: stored.Free()}, nil
}
