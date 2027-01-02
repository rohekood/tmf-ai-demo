// Package usecase implements the Customer Engagement use cases.
package usecase

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"tmf/services/customer-engagement/internal/core/domain"
	"tmf/services/customer-engagement/internal/core/ports"
)

// Service implements ports.Engagement.
type Service struct {
	repo      ports.Repository
	tm        ports.TransactionManager
	channel   ports.Channel
	customers ports.Customers
	rules     domain.Rules
	now       func() time.Time

	sendTimeout time.Duration
	channelType string
	lockWait    time.Duration
	lockPoll    time.Duration
	sleep       func(context.Context, time.Duration) error
}

// DefaultLockWait is how long deliver waits for a row another transaction holds: the send bound
// (DefaultSendTimeout, the longest a holder keeps the row while it sends) plus a margin for the
// holder's commit. The consumer's own retries (about 3.5s in all) are shorter than a send, so
// without this wait a valid event behind a slow resend would be dead-lettered. It stays below
// the consumer's message timeout (ConsumerMessageTimeout).
const DefaultLockWait = DefaultSendTimeout + 2*time.Second

// ConsumerMessageTimeout is the q.customer.engagement consumer's per-message timeout: cmd/server
// passes it to the consumer, and the send and lock-wait bounds must stay below it.
const ConsumerMessageTimeout = 30 * time.Second

// DefaultLockPoll is the pause between two looks at a held row.
const DefaultLockPoll = 250 * time.Millisecond

// WithLockWait sets how long deliver waits for a held row and how often it looks again
// (defaults DefaultLockWait, DefaultLockPoll).
func WithLockWait(wait, poll time.Duration) Option {
	return func(s *Service) { s.lockWait, s.lockPoll = wait, poll }
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// lockForDelivery takes the message's row lock for deliver. A row another transaction holds is
// looked at again every lockPoll until lockWait has passed on the service clock, counted from the
// first look, so the time each lock query takes counts and the bound is exact (the last pause is
// cut to what is left). The holder is sending the message and settles within the send bound; if
// the row is still held at the deadline, domain.ErrResendInProgress is returned and the consumer
// retries the event.
//
// The wait happens inside deliver's transaction, which stays open (idle in transaction, one
// pooled connection) and keeps the consumer loop busy: see the engagement service's
// docs/ARCHITECTURE.md, section 2, for the cost and the options not taken.
func (s *Service) lockForDelivery(ctx context.Context, id string) (domain.Message, error) {
	deadline := s.now().Add(s.lockWait)
	for {
		m, err := s.repo.LockMessageForResend(ctx, id)
		if !errors.Is(err, domain.ErrResendInProgress) {
			return m, err
		}
		left := deadline.Sub(s.now())
		if left <= 0 {
			return m, err
		}
		if err := s.sleep(ctx, min(s.lockPoll, left)); err != nil {
			return domain.Message{}, err
		}
	}
}

// DefaultSendTimeout bounds one Channel.Send. The send runs inside the open row-lock transaction
// (the claim of deliver, the lock of Resend), which holds a pooled connection, so the bound must
// stay below the database's statement and idle-in-transaction timeouts and below the consumer's
// 30s message timeout: a provider that hangs becomes a refused send instead of a stuck lock.
const DefaultSendTimeout = 10 * time.Second

// WithSendTimeout sets the bound of one Channel.Send (default DefaultSendTimeout).
func WithSendTimeout(d time.Duration) Option { return func(s *Service) { s.sendTimeout = d } }

// send hands the message to the channel under the send deadline.
func (s *Service) send(ctx context.Context, m domain.Message) error {
	ctx, cancel := context.WithTimeout(ctx, s.sendTimeout)
	defer cancel()
	return s.channel.Send(ctx, m)
}

// WithChannelType sets the messageType recorded on the messages it sends (default domain.ChannelLog).
func WithChannelType(t string) Option { return func(s *Service) { s.channelType = t } }

// Option tunes the service.
type Option func(*Service)

// WithRules sets the points rules (the zero value is the default: no expiry, 1 point = 0.01, at most 50% of an order).
func WithRules(r domain.Rules) Option { return func(s *Service) { s.rules = r } }

// New returns the service over its repository, transaction manager, notification channel and
// customer lookup.
func New(repo ports.Repository, tm ports.TransactionManager, channel ports.Channel, customers ports.Customers, opts ...Option) *Service {
	s := &Service{repo: repo, tm: tm, channel: channel, customers: customers, now: time.Now, sendTimeout: DefaultSendTimeout, channelType: domain.ChannelLog,
		lockWait: DefaultLockWait, lockPoll: DefaultLockPoll, sleep: sleepCtx}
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

// OrderCompleted notifies the customer, then accrues the order's points. Both are idempotent per
// order, so a repeat (a retry, or an operator's replay of a dead letter) repeats neither. The notification comes
// first so that an order whose points cannot be decided (a customer of unknown type, or an item of unknown VAT
// rate for a B2C customer, dead-lettered for an operator) still tells its customer the order is completed.
func (s *Service) OrderCompleted(ctx context.Context, e domain.OrderEvent) error {
	e, skip, err := s.triage(ctx, e, "order completed", false)
	if skip {
		return err
	}
	if err := s.notify(ctx, domain.TypeOrderCompleted, e); err != nil {
		return err
	}
	return s.accrue(ctx, e)
}

// accrue credits the completed order's points on the basis its customer's type decides: gross
// (VAT included) for a B2C customer, net for a B2B one. A customer whose type cannot be
// determined earns nothing and the event fails (domain.ErrUnclassifiedCustomer): it is never
// guessed at. Neither is a B2C item's unknown VAT rate: domain.ErrInvalidEvent, nothing credited.
func (s *Service) accrue(ctx context.Context, e domain.OrderEvent) error {
	a, err := s.priceAccrual(ctx, e)
	if err != nil {
		return err
	}
	var accrued bool
	if err := s.tm.Run(ctx, func(ctx context.Context) (err error) {
		accrued, err = s.repo.Accrue(ctx, a, uuid.NewString())
		return err
	}); err != nil {
		return err
	}
	if accrued {
		slog.InfoContext(ctx, "loyalty points accrued", "orderId", e.OrderID, "customerId", e.CustomerID,
			"points", a.Points, "customerType", a.CustomerType)
	} else {
		slog.InfoContext(ctx, "loyalty points already accrued for the order", "orderId", e.OrderID)
	}
	return nil
}

// priceAccrual decides the accrual of the completed order: the customer's type now, then the
// points on that basis. It writes nothing.
func (s *Service) priceAccrual(ctx context.Context, e domain.OrderEvent) (domain.Accrual, error) {
	customerType, err := s.customerType(ctx, e.CustomerID)
	if err != nil {
		return domain.Accrual{}, err
	}
	return s.priceFor(ctx, e, customerType)
}

// priceFor prices the completed order's points for a customer of the type already decided.
func (s *Service) priceFor(ctx context.Context, e domain.OrderEvent, customerType string) (domain.Accrual, error) {
	points, basis, currency, err := domain.PointsRule(e.Items, customerType == domain.CustomerB2C)
	if err != nil {
		if errors.Is(err, domain.ErrInvalidEvent) {
			slog.ErrorContext(ctx, "loyalty points not credited: the order cannot be priced for points, dead-lettered for an operator",
				"orderId", e.OrderID, "customerId", e.CustomerID, "customerType", customerType, "error", err)
		}
		return domain.Accrual{}, err
	}
	a := domain.Accrual{
		ID: uuid.NewString(), CustomerID: e.CustomerID, OrderID: e.OrderID, CustomerType: customerType,
		Points: points, Basis: basis, Currency: currency, CreatedAt: s.now().UTC(),
	}
	a.ExpiresAt = s.rules.ExpiresAt(a.CreatedAt)
	return a, nil
}

// RecordDeadLetter keeps the completed event the consumer gave up on, with the reason its error
// names, so an operator can list it and replay it by order id. An event without a valid orderId
// and customerId cannot be replayed by order id (an invalid event is not replayable at all) and is
// refused. The write is its own transaction under the system user.
func (s *Service) RecordDeadLetter(ctx context.Context, e domain.OrderEvent, cause error) error {
	e.CustomerID = domain.CanonicalCustomerID(e.CustomerID)
	if err := e.Validate(); err != nil {
		return err
	}
	if !domain.ValidCustomerID(e.CustomerID) {
		return fmt.Errorf("%w: customerId is empty", domain.ErrInvalidEvent)
	}
	d := domain.DeadLetter{
		OrderID: e.OrderID, CustomerID: e.CustomerID, Items: e.Items, Reason: domain.ReasonOf(cause),
		Detail: cause.Error(), State: domain.DeadLetterOpen, DeadLetteredAt: s.now().UTC(),
	}
	return s.tm.Run(ctx, func(ctx context.Context) error { return s.repo.SaveDeadLetter(ctx, d) })
}

// ListDeadLetters is the operator's list of dead-lettered completed events.
func (s *Service) ListDeadLetters(ctx context.Context, state, reason string, offset, limit int) ([]domain.DeadLetter, int64, error) {
	if state != "" && state != domain.DeadLetterOpen && state != domain.DeadLetterAccrued {
		return nil, 0, domain.ErrInvalidRequest
	}
	if reason != "" && !domain.ValidReason(reason) {
		return nil, 0, domain.ErrInvalidRequest
	}
	return s.repo.ListDeadLetters(ctx, state, reason, offset, limit)
}

// ReplayCompleted re-accrues a dead-lettered completed order, as the operator's action. The
// customer is looked up in Customer Management (5 s timeout) before the transaction, not inside
// it: the dead letter row lock is one pooled connection and must not wait on a remote call. The
// transaction (lock, accrue, settle) then re-validates what the lookup assumed (the order is
// still unaccrued, the dead letter still names the customer looked up), so a second replay either
// finds the row held (domain.ErrReplayInProgress) or, once the first committed, finds the order
// accrued and changes nothing; the accrual's unique key per order is the backstop. The customer's
// type is read now, so a customer fixed in Customer Management since the dead letter earns on the
// basis of today's type. The order-completed notification is not repeated: it is sent before the
// points, so it went out at the first attempt. A cause that still stands leaves the dead letter
// open with its (new) reason and answers a *domain.ReplayRefused; any other failure rolls
// everything back.
func (s *Service) ReplayCompleted(ctx context.Context, orderID string) (domain.Replay, error) {
	if _, err := uuid.Parse(orderID); err != nil {
		return domain.Replay{}, domain.ErrNotFound
	}
	seen, err := s.repo.GetDeadLetter(ctx, orderID)
	if err != nil {
		return domain.Replay{}, err
	}
	var looked bool
	var customerType string
	var lookupErr error
	if seen.State == domain.DeadLetterOpen {
		done, err := s.repo.HasAccrual(ctx, orderID)
		if err != nil {
			return domain.Replay{}, err
		}
		if !done {
			customerType, lookupErr = s.customerType(ctx, seen.CustomerID)
			looked = true
		}
	}
	var out domain.Replay
	var refused error
	if err := s.tm.Run(ctx, func(ctx context.Context) error {
		d, err := s.repo.LockDeadLetter(ctx, orderID)
		if err != nil {
			return err
		}
		out.DeadLetter = d
		if d.State == domain.DeadLetterAccrued {
			return nil
		}
		at := s.now().UTC()
		settle := func(state, reason, detail string) error {
			out.DeadLetter.State, out.DeadLetter.Reason, out.DeadLetter.Detail = state, reason, detail
			out.DeadLetter.Replays++
			out.DeadLetter.ReplayedAt = &at
			return s.repo.SettleDeadLetter(ctx, orderID, state, reason, detail, at)
		}
		done, err := s.repo.HasAccrual(ctx, orderID)
		if err != nil {
			return err
		}
		if done {
			return settle(domain.DeadLetterAccrued, d.Reason, d.Detail)
		}
		if !looked || d.CustomerID != seen.CustomerID {
			// Re-validation failed: the dead letter changed under the lookup (the event was
			// dead-lettered again for another customer), so look up again, now under the lock.
			customerType, lookupErr = s.customerType(ctx, d.CustomerID)
		}
		var a domain.Accrual
		if lookupErr == nil {
			a, lookupErr = s.priceFor(ctx, d.Event(), customerType)
		}
		if err := lookupErr; err != nil {
			if reason := domain.ReasonOf(err); reason != domain.ReasonOther {
				refused = &domain.ReplayRefused{Reason: reason, Err: err}
				return settle(domain.DeadLetterOpen, reason, err.Error())
			}
			return err
		}
		out.Credited, err = s.repo.Accrue(ctx, a, uuid.NewString())
		if err != nil {
			return err
		}
		out.Points = a.Points
		return settle(domain.DeadLetterAccrued, d.Reason, d.Detail)
	}); err != nil {
		return domain.Replay{}, err
	}
	if refused != nil {
		return out, refused
	}
	slog.WarnContext(ctx, "completed order replayed by an operator", "orderId", orderID,
		"customerId", out.DeadLetter.CustomerID, "credited", out.Credited, "points", out.Points)
	return out, nil
}

// customerType looks the customer up in Customer Management and classifies it. An unknown customer
// or a party type that is neither Individual nor Organization is ErrUnclassifiedCustomer; a failed
// lookup is returned as it is (the consumer retries three times, then dead-letters the event to
// q.customer.engagement.dlq with reason customer_lookup_failed; nothing redelivers it, an operator
// replays it, and the events behind it wait meanwhile unless the client's circuit breaker is open).
func (s *Service) customerType(ctx context.Context, customerID string) (string, error) {
	partyType, err := s.customers.PartyType(ctx, customerID)
	if errors.Is(err, domain.ErrNotFound) {
		return "", fmt.Errorf("%w: customer %s is unknown to Customer Management", domain.ErrUnclassifiedCustomer, customerID)
	}
	if err != nil {
		return "", err
	}
	t, err := domain.CustomerType(partyType)
	if err != nil {
		return "", fmt.Errorf("%w: customer %s has party type %q", err, customerID, partyType)
	}
	return t, nil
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

// Redeem spends points of the customer as a discount on an order of orderAmount, once per
// reference: a repeat (a redelivered command, a retried request) spends nothing more and succeeds.
// The points may pay for at most the configured share of the order (domain.ErrRedemptionTooLarge)
// and the balance never goes negative: more than the unexpired, unreversed points left is
// domain.ErrInsufficientPoints. It returns the discount the points are worth in the order's
// currency (ISO 4217), rounded down to the currency's minor unit.
func (s *Service) Redeem(ctx context.Context, customerID string, points int64, reference, orderAmount, currency string) (string, error) {
	customerID = domain.CanonicalCustomerID(customerID)
	if !domain.ValidCustomerID(customerID) || points <= 0 || reference == "" || len(reference) > domain.MaxReferenceLen {
		return "", domain.ErrInvalidRequest
	}
	limit, err := s.rules.Limit(orderAmount, currency)
	if err != nil {
		return "", err
	}
	if points > limit.MaxPoints {
		return "", domain.ErrRedemptionTooLarge
	}
	var applied bool
	if err := s.tm.Run(ctx, func(ctx context.Context) (err error) {
		applied, err = s.repo.Redeem(ctx, uuid.NewString(), customerID, points, reference, s.now().UTC())
		return err
	}); err != nil {
		return "", err
	}
	if !applied {
		slog.InfoContext(ctx, "loyalty redemption already applied", "customerId", customerID, "reference", reference)
	}
	return s.rules.Discount(points, currency), nil
}

// RedemptionLimit is the most points an order of orderAmount may be paid with.
func (s *Service) RedemptionLimit(orderAmount, currency string) (domain.RedemptionLimit, error) {
	return s.rules.Limit(orderAmount, currency)
}

// expireBatch is how many due lots one sweep step reads.
const expireBatch = 100

// maxExpireFailures bounds how many failing lots one sweep skips before it gives up: the lots
// already skipped are excluded from every later read, so the bound also caps that list.
const maxExpireFailures = 50

// ExpirePoints forfeits the unspent points of every accrual whose expiry has passed, each in its
// own transaction (one lot's failure does not undo the others'), and returns the points taken. A
// lot that was spent, reversed or expired meanwhile takes nothing.
//
// A lot that fails is logged, counted and left out of the rest of the sweep (DueLots reads oldest
// expiry first, so retrying it would block every later lot and a tight loop would never end); the
// other lots are still forfeited. The sweep then returns an error naming how many failed and the
// first failure, so the caller's alert sees it, and the next sweep tries the lot again. After
// maxExpireFailures failing lots the sweep stops.
func (s *Service) ExpirePoints(ctx context.Context) (int64, error) {
	var total int64
	var failed []string
	var firstErr error
	for {
		at := s.now().UTC()
		lots, err := s.repo.DueLots(ctx, at, expireBatch, failed)
		if err != nil {
			return total, err
		}
		var taken int64
		failedHere := 0
		for _, lot := range lots {
			var points int64
			if err := s.tm.Run(ctx, func(ctx context.Context) (err error) {
				points, err = s.repo.Expire(ctx, lot.ID, uuid.NewString(), at)
				return err
			}); err != nil {
				if ctx.Err() != nil {
					return total + taken, err
				}
				slog.ErrorContext(ctx, "loyalty lot expiry failed, skipping it", "lotId", lot.ID, "error", err)
				if firstErr == nil {
					firstErr = fmt.Errorf("lot %s: %w", lot.ID, err)
				}
				failed = append(failed, lot.ID)
				failedHere++
				if len(failed) >= maxExpireFailures {
					return total + taken, expireFailure(len(failed), firstErr)
				}
				continue
			}
			taken += points
		}
		total += taken
		// A full batch may hide more; a batch that took nothing and failed nothing would only
		// repeat itself.
		if len(lots) < expireBatch || (taken == 0 && failedHere == 0) {
			break
		}
	}
	if len(failed) > 0 {
		return total, expireFailure(len(failed), firstErr)
	}
	return total, nil
}

func expireFailure(n int, first error) error {
	return fmt.Errorf("%d loyalty lot(s) failed to expire, the rest were swept; first failure: %w", n, first)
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
	e.CustomerID = domain.CanonicalCustomerID(e.CustomerID)
	if e.CustomerID == "" {
		slog.WarnContext(ctx, what+" event without a customerId: nothing sent, nothing accrued", "orderId", e.OrderID)
		return e, true, nil
	}
	return e, false, nil
}

// notify stores the order's message of typ (once: unique per order and type), sends it through the
// channel and marks it sent. A failed send is counted: below the ceiling the error is returned, so
// the consumer retries the event (three attempts in all) and dead-letters it if they all fail; at the ceiling the message becomes failed and the event is
// acknowledged (retrying would not help; the message waits for an operator). A message already
// completed or failed is not sent again.
func (s *Service) notify(ctx context.Context, typ string, e domain.OrderEvent) error {
	return s.deliver(ctx, domain.NewMessage(typ, e.CustomerID, e.OrderID, s.now()))
}

// BillIssued tells the customer a bill was issued: one message per bill (unique per bill and
// type), sent through the channel like the order messages, with the same retry and ceiling. An
// event that fails validation is refused (domain.ErrInvalidEvent, dead-lettered for an operator): a
// bill notice is never dropped silently, as the event has no customer-less case.
func (s *Service) BillIssued(ctx context.Context, e domain.BillEvent) error {
	e.CustomerID = domain.CanonicalCustomerID(e.CustomerID)
	if err := e.Validate(); err != nil {
		return err
	}
	return s.deliver(ctx, domain.NewBillMessage(e, s.now()))
}

// AppointmentBooked tells the customer their visit is booked: one message per appointment (unique
// per appointment and type), sent like the order messages. The customer is the event's, else that
// of the event's order from the order's earlier messages; a visit with neither (booked by hand) is
// logged and dropped, nobody to notify and a redelivery would not help.
func (s *Service) AppointmentBooked(ctx context.Context, e domain.AppointmentEvent) error {
	return s.appointmentNotify(ctx, domain.TypeAppointmentBooked, e, true)
}

// AppointmentCompleted tells the customer their visit is done. evt.workorder.completed names no
// customer, so it is that of the appointment's booking notification, else of the order's messages.
func (s *Service) AppointmentCompleted(ctx context.Context, e domain.AppointmentEvent) error {
	return s.appointmentNotify(ctx, domain.TypeAppointmentCompleted, e, false)
}

func (s *Service) appointmentNotify(ctx context.Context, typ string, e domain.AppointmentEvent, needSlot bool) error {
	if e.AppointmentID == "" {
		slog.InfoContext(ctx, "workforce event without an appointment id: nothing sent", "type", typ)
		return nil
	}
	if err := e.Validate(needSlot); err != nil {
		return err
	}
	e.CustomerID = domain.CanonicalCustomerID(e.CustomerID)
	if e.CustomerID == "" {
		customer, err := s.repo.AppointmentCustomer(ctx, e.AppointmentID)
		if err != nil {
			return err
		}
		e.CustomerID = customer
	}
	if e.CustomerID == "" && e.ValidOrderRef() {
		customer, err := s.repo.OrderCustomer(ctx, e.OrderID)
		if err != nil {
			return err
		}
		e.CustomerID = customer
	}
	if e.CustomerID == "" {
		slog.WarnContext(ctx, "appointment event without a customer: nothing sent", "type", typ, "appointmentId", e.AppointmentID)
		return nil
	}
	return s.deliver(ctx, domain.NewAppointmentMessage(typ, e.CustomerID, e, s.now()))
}

// deliver stores the message (once), claims it, sends it through the channel and marks it sent;
// see notify. It is a send-state machine in three steps, so that a crash can never send twice:
//
//  1. store and claim, one transaction: the message row is created, locked (the lock Resend takes,
//     SELECT ... FOR UPDATE SKIP LOCKED) and moved to inProgress, and that commits;
//  2. send, outside any transaction (no row lock or pooled connection is held while the provider
//     answers);
//  3. settle, one transaction: completed, or the failed send counted (initial again below the
//     ceiling, failed at it).
//
// A crash between 2 and 3 leaves the row inProgress. Nothing sends an inProgress message (the
// redelivered event finds it claimed and is acknowledged), so the customer gets at most one send;
// an operator's resend takes a claim over once domain.StaleClaim has passed. The price is that a
// send that did not happen because the process died before it is not retried by itself either: an
// inProgress message older than StaleClaim is the operator's to resend. A row another
// transaction holds during step 1 is waited for up to DefaultLockWait (lockForDelivery); if it is
// still held, domain.ErrResendInProgress has the event redelivered. The send's own error is
// returned after the settle commits.
func (s *Service) deliver(ctx context.Context, m domain.Message) error {
	m.ChannelType = s.channelType
	msg, claimed, err := s.claim(ctx, m)
	if err != nil || !claimed {
		return err
	}
	sendErr := s.send(ctx, msg)
	// The settle is not cancelled with the event (a shutdown right after a successful send must
	// still record it), only bounded.
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()
	var failedAt string
	if err := s.tm.Run(settleCtx, func(ctx context.Context) error {
		if sendErr != nil {
			var err error
			failedAt, err = s.repo.RecordSendFailure(ctx, msg.ID, domain.MaxSendAttempts)
			return err
		}
		return s.repo.MarkMessageSent(ctx, msg.ID, s.now().UTC())
	}); err != nil {
		refKey, refID := msg.Ref()
		slog.ErrorContext(ctx, "notification send not settled, the message stays inProgress for an operator",
			"messageId", msg.ID, "type", msg.Type, refKey, refID, "sent", sendErr == nil)
		return err
	}
	if sendErr == nil {
		return nil
	}
	if failedAt != domain.StateFailed {
		return sendErr
	}
	// The cause is not logged here: a real channel's error may carry the contact it resolved, so
	// the channel logs its own redacted cause.
	refKey, refID := msg.Ref()
	slog.ErrorContext(ctx, "notification failed after the send attempts, left for an operator",
		"messageId", msg.ID, "type", msg.Type, refKey, refID, "attempts", domain.MaxSendAttempts)
	return nil
}

// settleTimeout bounds the transaction that records the outcome of a send.
const settleTimeout = 10 * time.Second

// claim is step 1 of deliver: it stores the message and claims it for sending. claimed is false
// when there is nothing to send (the message is settled or another sender claimed it).
func (s *Service) claim(ctx context.Context, m domain.Message) (msg domain.Message, claimed bool, err error) {
	err = s.tm.Run(ctx, func(ctx context.Context) error {
		stored, _, err := s.repo.CreateMessage(ctx, m)
		if err != nil {
			return err
		}
		if stored.State != domain.StateInitial {
			return nil
		}
		if msg, err = s.lockForDelivery(ctx, stored.ID); err != nil {
			return err
		}
		if msg.State != domain.StateInitial {
			return nil
		}
		if err := s.repo.ClaimMessage(ctx, msg.ID, s.now().UTC()); err != nil {
			return err
		}
		claimed = true
		return nil
	})
	return msg, claimed && err == nil, err
}

func (s *Service) GetMessage(ctx context.Context, id string) (domain.Message, error) {
	if _, err := uuid.Parse(id); err != nil {
		return domain.Message{}, domain.ErrNotFound
	}
	return s.repo.GetMessage(ctx, id)
}

// Resend sends a failed or initial message once more, as the operator's action, in the same three
// steps as deliver: claim (row lock, state check, inProgress, commit), send outside the
// transaction, settle. A second resend, or the event consumer, finds the message inProgress and
// gets domain.ErrResendInProgress until the claim is older than domain.StaleClaim (the sender died
// between its send and its mark: the operator then takes the claim over, knowing the first send may
// have reached the customer). Its failed-send count is reset: a success leaves 0, a refusal leaves
// the message failed with the one refusal counted. A message completed already is returned as it
// is, sent by no one.
func (s *Service) Resend(ctx context.Context, id string) (domain.Message, error) {
	if _, err := uuid.Parse(id); err != nil {
		return domain.Message{}, domain.ErrNotFound
	}
	var out domain.Message
	var send bool
	if err := s.tm.Run(ctx, func(ctx context.Context) error {
		m, err := s.repo.LockMessageForResend(ctx, id)
		if err != nil {
			return err
		}
		out = m
		switch {
		case m.State == domain.StateCompleted:
			return nil
		case m.State == domain.StateInProgress && (m.ClaimedAt == nil || s.now().Sub(*m.ClaimedAt) < domain.StaleClaim):
			return domain.ErrResendInProgress
		}
		send = true
		return s.repo.ClaimMessage(ctx, id, s.now().UTC())
	}); err != nil {
		return domain.Message{}, err
	}
	if !send {
		return out, nil
	}
	refused := s.send(ctx, out) != nil
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()
	if err := s.tm.Run(settleCtx, func(ctx context.Context) error {
		if refused {
			// The cause is not logged: a real channel's error may carry the contact it resolved.
			out.State, out.Attempts = domain.StateFailed, 1
			return s.repo.FailResend(ctx, id)
		}
		at := s.now().UTC()
		out.State, out.Attempts, out.SendTime = domain.StateCompleted, 0, &at
		return s.repo.CompleteResend(ctx, id, at)
	}); err != nil {
		return domain.Message{}, err
	}
	if refused {
		refKey, refID := out.Ref()
		slog.ErrorContext(ctx, "resend refused by the channel, the message stays failed",
			"messageId", id, "type", out.Type, refKey, refID)
		return out, domain.ErrSendFailed
	}
	return out, nil
}

func (s *Service) ListMessages(ctx context.Context, customerID string, offset, limit int) ([]domain.Message, int64, error) {
	customerID = domain.CanonicalCustomerID(customerID)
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
	customerID = domain.CanonicalCustomerID(customerID)
	if !domain.ValidCustomerID(customerID) {
		return nil, domain.ErrInvalidRequest
	}
	return s.repo.ListAccounts(ctx, customerID)
}

func (s *Service) ListTransactions(ctx context.Context, customerID string, offset, limit int) ([]domain.Transaction, int64, error) {
	customerID = domain.CanonicalCustomerID(customerID)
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
