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
	e, skip, err := s.triage(ctx, e, "order created", false)
	if skip {
		return err
	}
	return s.notify(ctx, domain.TypeOrderCreated, e)
}

// OrderCompleted accrues the order's points, then notifies the customer. Both are idempotent per
// order, so a redelivery (after a failure of either) repeats neither.
func (s *Service) OrderCompleted(ctx context.Context, e domain.OrderEvent) error {
	e, skip, err := s.triage(ctx, e, "order completed", false)
	if skip {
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

// OrderHeld notifies the customer that the order is on hold (a credit referral).
func (s *Service) OrderHeld(ctx context.Context, e domain.OrderEvent) error {
	e, skip, err := s.triage(ctx, e, "order held", true)
	if skip {
		return err
	}
	return s.notify(ctx, domain.TypeOrderHeld, e)
}

// OrderCancelled notifies the customer when the cancel command cancelled the order. A repeated
// cancel (already_cancelled) or one for an unknown order (not_found) changes nothing for the
// customer, so it sends nothing.
func (s *Service) OrderCancelled(ctx context.Context, e domain.OrderEvent) error {
	if e.Result != domain.ResultCancelled {
		return nil
	}
	e, skip, err := s.triage(ctx, e, "order cancelled", true)
	if skip {
		return err
	}
	return s.notify(ctx, domain.TypeOrderCancelled, e)
}

// OrderReviewed notifies the customer of a rejected review. An approval resumes the order, whose
// completion notifies; a conflict means the order was not in a state the decision applied to.
func (s *Service) OrderReviewed(ctx context.Context, e domain.OrderEvent) error {
	if e.Decision != domain.DecisionRejected || (e.Result != domain.ResultApplied && e.Result != domain.ResultAlreadyApplied) {
		return nil
	}
	e, skip, err := s.triage(ctx, e, "order rejected", true)
	if skip {
		return err
	}
	return s.notify(ctx, domain.TypeOrderRejected, e)
}

// triage decides what to do with an event before anything is written: an invalid one is refused
// (it can never be processed), one without a customer is logged and dropped (no one to notify, no
// account to credit, and a redelivery would not help), any other is processed. With resolve, a
// missing customerId is first looked up from the order's earlier messages (the held, cancelled
// and reviewed events do not necessarily carry it); the event is returned with it filled in.
func (s *Service) triage(ctx context.Context, e domain.OrderEvent, what string, resolve bool) (domain.OrderEvent, bool, error) {
	if err := e.Validate(); err != nil {
		return e, true, err
	}
	if e.CustomerID == "" && resolve {
		customer, err := s.repo.OrderCustomer(ctx, e.OrderID)
		if err != nil {
			return e, true, err
		}
		e.CustomerID = customer
	}
	if e.CustomerID == "" {
		slog.WarnContext(ctx, what+" event without a customerId: nothing sent, nothing accrued", "orderId", e.OrderID)
		return e, true, nil
	}
	return e, false, nil
}

// notify stores the order's message of typ (once: unique per order and type), sends it through the
// channel and marks it sent. A failed send is counted: below the ceiling the error is returned, so
// the event is retried and redelivered; at the ceiling the message becomes failed and the event is
// acknowledged (a redelivery would not help; the message waits for an operator). A message already
// completed or failed is not sent again.
func (s *Service) notify(ctx context.Context, typ string, e domain.OrderEvent) error {
	var msg domain.Message
	if err := s.tm.Run(ctx, func(ctx context.Context) (err error) {
		msg, _, err = s.repo.CreateMessage(ctx, domain.NewMessage(typ, e.CustomerID, e.OrderID, s.now()))
		return err
	}); err != nil {
		return err
	}
	if msg.State != domain.StateInitial {
		return nil
	}
	if sendErr := s.channel.Send(ctx, msg); sendErr != nil {
		return s.sendFailed(ctx, msg, sendErr)
	}
	return s.tm.Run(ctx, func(ctx context.Context) error {
		return s.repo.MarkMessageSent(ctx, msg.ID, s.now().UTC())
	})
}

// sendFailed counts the failed send and decides between a retry (the error) and giving up.
func (s *Service) sendFailed(ctx context.Context, msg domain.Message, sendErr error) error {
	var state string
	if err := s.tm.Run(ctx, func(ctx context.Context) (err error) {
		state, err = s.repo.RecordSendFailure(ctx, msg.ID, domain.MaxSendAttempts)
		return err
	}); err != nil {
		return err
	}
	if state != domain.StateFailed {
		return sendErr
	}
	// The cause is not logged here: a real channel's error may carry the contact it resolved, so
	// the channel logs its own redacted cause.
	slog.ErrorContext(ctx, "notification failed after the send attempts, left for an operator",
		"messageId", msg.ID, "type", msg.Type, "orderId", msg.OrderID, "attempts", domain.MaxSendAttempts)
	return nil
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
