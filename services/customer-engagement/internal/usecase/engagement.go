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
	rules   domain.Rules
	now     func() time.Time
}

// Option tunes the service.
type Option func(*Service)

// WithRules sets the points rules (the zero value is the default: net basis, no expiry).
func WithRules(r domain.Rules) Option { return func(s *Service) { s.rules = r } }

// New returns the service over its repository, transaction manager and notification channel.
func New(repo ports.Repository, tm ports.TransactionManager, channel ports.Channel, opts ...Option) *Service {
	s := &Service{repo: repo, tm: tm, channel: channel, now: time.Now}
	for _, o := range opts {
		o(s)
	}
	return s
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
	points, basis, currency, err := domain.PointsRule(e.Items, s.rules.Gross)
	if err != nil {
		return err
	}
	a := domain.Accrual{
		ID: uuid.NewString(), CustomerID: e.CustomerID, OrderID: e.OrderID,
		Points: points, Basis: basis, Currency: currency, CreatedAt: s.now().UTC(),
	}
	a.ExpiresAt = s.rules.ExpiresAt(a.CreatedAt)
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

// OrderCancelled reverses the order's loyalty points and notifies the customer when the cancel
// command cancelled the order. The reversal also runs for already_cancelled (idempotent per
// order, and the safety net for a cancelled event that was lost); an unknown order (not_found)
// changes nothing, and neither a repeated cancel nor an unknown order sends a notification.
func (s *Service) OrderCancelled(ctx context.Context, e domain.OrderEvent) error {
	if e.Result != domain.ResultCancelled && e.Result != domain.ResultAlreadyCancelled {
		return nil
	}
	if err := e.Validate(); err != nil {
		return err
	}
	if err := s.reversePoints(ctx, e.OrderID); err != nil {
		return err
	}
	if e.Result != domain.ResultCancelled {
		return nil
	}
	e, skip, err := s.triage(ctx, e, "order cancelled", true)
	if skip {
		return err
	}
	return s.notify(ctx, domain.TypeOrderCancelled, e)
}

// reversePoints takes back what of the order's points is still unspent, once per order. An order
// that never accrued (cancelled before it completed) has none to reverse.
func (s *Service) reversePoints(ctx context.Context, orderID string) error {
	var rev domain.Reversal
	if err := s.tm.Run(ctx, func(ctx context.Context) (err error) {
		rev, err = s.repo.Reverse(ctx, orderID, uuid.NewString(), s.now().UTC())
		return err
	}); err != nil {
		return err
	}
	switch {
	case !rev.Found:
		slog.InfoContext(ctx, "cancelled order has no loyalty points to reverse", "orderId", orderID)
	case !rev.Applied:
		slog.InfoContext(ctx, "loyalty points already reversed for the order", "orderId", orderID)
	default:
		slog.InfoContext(ctx, "loyalty points reversed", "orderId", orderID, "points", rev.Points)
	}
	return nil
}

// Redeem spends points of the customer under reference, once per reference: a repeat (a
// redelivered command, a retried request) spends nothing more and succeeds. The balance never goes
// negative: more than the unexpired, unreversed points left is domain.ErrInsufficientPoints.
func (s *Service) Redeem(ctx context.Context, customerID string, points int64, reference string) error {
	if !domain.ValidCustomerID(customerID) || points <= 0 || reference == "" || len(reference) > domain.MaxReferenceLen {
		return domain.ErrInvalidRequest
	}
	var applied bool
	if err := s.tm.Run(ctx, func(ctx context.Context) (err error) {
		applied, err = s.repo.Redeem(ctx, uuid.NewString(), customerID, points, reference, s.now().UTC())
		return err
	}); err != nil {
		return err
	}
	if !applied {
		slog.InfoContext(ctx, "loyalty redemption already applied", "customerId", customerID, "reference", reference)
	}
	return nil
}

// expireBatch is how many due lots one sweep step reads.
const expireBatch = 100

// ExpirePoints forfeits the unspent points of every accrual whose expiry has passed, each in its
// own transaction (one lot's failure does not undo the others'), and returns the points taken. A
// lot that was spent, reversed or expired meanwhile takes nothing.
func (s *Service) ExpirePoints(ctx context.Context) (int64, error) {
	var total int64
	for {
		at := s.now().UTC()
		lots, err := s.repo.DueLots(ctx, at, expireBatch)
		if err != nil {
			return total, err
		}
		var taken int64
		for _, lot := range lots {
			var points int64
			if err := s.tm.Run(ctx, func(ctx context.Context) (err error) {
				points, err = s.repo.Expire(ctx, lot.ID, uuid.NewString(), at)
				return err
			}); err != nil {
				return total, err
			}
			taken += points
		}
		total += taken
		// A full batch may hide more; a batch that took nothing would only repeat itself.
		if len(lots) < expireBatch || taken == 0 {
			return total, nil
		}
	}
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

func (s *Service) ListTransactions(ctx context.Context, customerID string, offset, limit int) ([]domain.Transaction, int64, error) {
	if !domain.ValidCustomerID(customerID) {
		return nil, 0, domain.ErrInvalidRequest
	}
	return s.repo.ListTransactions(ctx, customerID, offset, limit)
}

func (s *Service) GetTransaction(ctx context.Context, id string) (domain.Transaction, error) {
	if _, err := uuid.Parse(id); err != nil {
		return domain.Transaction{}, domain.ErrNotFound
	}
	return s.repo.GetTransaction(ctx, id)
}
