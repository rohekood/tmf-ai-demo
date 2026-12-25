// Package usecase implements the Customer Engagement use cases.
package usecase

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"tmf/services/customer-engagement/internal/core/domain"
	"tmf/services/customer-engagement/internal/core/ports"
)

// Service implements ports.Engagement.
type Service struct {
	repo    ports.Repository
	tm      ports.TransactionManager
	channel ports.Channel
	now     func() time.Time
}

// New returns the service over its repository, transaction manager and notification channel.
func New(repo ports.Repository, tm ports.TransactionManager, channel ports.Channel) *Service {
	return &Service{repo: repo, tm: tm, channel: channel, now: time.Now}
}

var _ ports.Engagement = (*Service)(nil)

// OrderCreated notifies the customer that the order was received.
func (s *Service) OrderCreated(ctx context.Context, e domain.OrderEvent) error {
	if skip, err := triage(ctx, e, "order created"); skip {
		return err
	}
	return s.notify(ctx, domain.TypeOrderCreated, e)
}

// OrderCompleted accrues the order's points, then notifies the customer. Both are idempotent per
// order, so a redelivery (after a failure of either) repeats neither.
func (s *Service) OrderCompleted(ctx context.Context, e domain.OrderEvent) error {
	if skip, err := triage(ctx, e, "order completed"); skip {
		return err
	}
	points, basis, currency, err := domain.PointsRule(e.Items)
	if err != nil {
		return err
	}
	a := domain.Accrual{
		ID: uuid.NewString(), CustomerID: e.CustomerID, OrderID: e.OrderID,
		Points: points, Basis: basis, Currency: currency, CreatedAt: s.now().UTC(),
	}
	var accrued bool
	if err := s.tm.Run(ctx, func(ctx context.Context) (err error) {
		accrued, err = s.repo.Accrue(ctx, a, uuid.NewString())
		return err
	}); err != nil {
		return err
	}
	if accrued {
		slog.InfoContext(ctx, "loyalty points accrued", "orderId", e.OrderID, "customerId", e.CustomerID, "points", points)
	} else {
		slog.InfoContext(ctx, "loyalty points already accrued for the order", "orderId", e.OrderID)
	}
	return s.notify(ctx, domain.TypeOrderCompleted, e)
}

// triage decides what to do with an event before anything is written: an invalid one is refused
// (it can never be processed), one without a customer is logged and dropped (no one to notify, no
// account to credit, and a redelivery would not help), any other is processed.
func triage(ctx context.Context, e domain.OrderEvent, what string) (skip bool, err error) {
	if err := e.Validate(); err != nil {
		return true, err
	}
	if e.CustomerID == "" {
		slog.WarnContext(ctx, what+" event without a customerId: nothing sent, nothing accrued", "orderId", e.OrderID)
		return true, nil
	}
	return false, nil
}

// notify stores the order's message of typ (once: unique per order and type), sends it through the
// channel and marks it sent. A failure after the insert leaves the message initial, so the
// redelivery sends it again; a message already completed is not sent twice.
func (s *Service) notify(ctx context.Context, typ string, e domain.OrderEvent) error {
	var msg domain.Message
	if err := s.tm.Run(ctx, func(ctx context.Context) (err error) {
		msg, _, err = s.repo.CreateMessage(ctx, domain.NewMessage(typ, e.CustomerID, e.OrderID, s.now()))
		return err
	}); err != nil {
		return err
	}
	if msg.State == domain.StateCompleted {
		return nil
	}
	if err := s.channel.Send(ctx, msg); err != nil {
		return err
	}
	return s.tm.Run(ctx, func(ctx context.Context) error {
		return s.repo.MarkMessageSent(ctx, msg.ID, s.now().UTC())
	})
}

func (s *Service) GetMessage(ctx context.Context, id string) (domain.Message, error) {
	if _, err := uuid.Parse(id); err != nil {
		return domain.Message{}, domain.ErrNotFound
	}
	return s.repo.GetMessage(ctx, id)
}

func (s *Service) ListMessages(ctx context.Context, customerID string, offset, limit int) ([]domain.Message, int64, error) {
	if !domain.ValidCustomerID(customerID) {
		return nil, 0, domain.ErrInvalidRequest
	}
	return s.repo.ListMessages(ctx, customerID, offset, limit)
}

func (s *Service) GetAccount(ctx context.Context, id string) (domain.LoyaltyAccount, error) {
	if _, err := uuid.Parse(id); err != nil {
		return domain.LoyaltyAccount{}, domain.ErrNotFound
	}
	return s.repo.GetAccount(ctx, id)
}

func (s *Service) ListAccounts(ctx context.Context, customerID string) ([]domain.LoyaltyAccount, error) {
	if !domain.ValidCustomerID(customerID) {
		return nil, domain.ErrInvalidRequest
	}
	return s.repo.ListAccounts(ctx, customerID)
}
