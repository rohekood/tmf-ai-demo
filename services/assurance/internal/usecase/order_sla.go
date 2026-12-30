package usecase

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"tmf/services/assurance/internal/core/domain"
	"tmf/services/assurance/internal/core/ports"
)

// OrderSLA is the order level SLA clock (gap-025-assurance-b2b-order-sla): a clock per B2B product
// order from placed to fulfilled, and the monitor that marks an overdue one breached.
type OrderSLA struct {
	repo      ports.OrderSLARepository
	tm        ports.TransactionManager
	pub       ports.OrderSLAPublisher
	customers ports.Customers
	rules     domain.OrderSLARules
	now       func() time.Time
}

// OrderSLAOption configures an OrderSLA.
type OrderSLAOption func(*OrderSLA)

// WithOrderClock replaces the clock, for tests.
func WithOrderClock(now func() time.Time) OrderSLAOption { return func(s *OrderSLA) { s.now = now } }

// WithOrderSLARules replaces the rule table (default domain.DefaultOrderSLARules).
func WithOrderSLARules(r domain.OrderSLARules) OrderSLAOption {
	return func(s *OrderSLA) { s.rules = r }
}

// NewOrderSLA returns the order clock over its repository, transaction manager, publisher and
// Customer Management client.
func NewOrderSLA(repo ports.OrderSLARepository, tm ports.TransactionManager, pub ports.OrderSLAPublisher,
	customers ports.Customers, opts ...OrderSLAOption) *OrderSLA {
	s := &OrderSLA{repo: repo, tm: tm, pub: pub, customers: customers, rules: domain.DefaultOrderSLARules(), now: time.Now}
	for _, o := range opts {
		o(s)
	}
	return s
}

var (
	_ ports.OrderSLA   = (*OrderSLA)(nil)
	_ ports.SLAMonitor = (*OrderSLA)(nil)
)

// StartOrderClock asks Customer Management whether the order's customer is B2B (party type
// Organization) and, if so, stores the clock: due after the duration the rule table gives the
// customer. An order without a customer has no clock. The clock is unique per order, so a
// redelivered event starts nothing, an ended clock is never reopened by one, and an order that
// ended before this event was processed (a tombstone, see EndOrderClock) never gets a clock.
//
// A customer Customer Management does not know, or that has no known party type, is
// ErrUnclassifiedCustomer (dead-lettered). Any other lookup failure (no answer, an outage) is not
// an error: the order is stored pending, with the time it was placed, and StartPending asks again
// with a growing delay, so valid orders are never dead-lettered for an outage however long it lasts.
func (s *OrderSLA) StartOrderClock(ctx context.Context, o domain.PlacedOrder) (bool, error) {
	if err := o.Validate(); err != nil {
		return false, err
	}
	if o.CustomerID == "" {
		slog.InfoContext(ctx, "order has no customer, no SLA clock", "orderId", o.OrderID)
		return false, nil
	}
	existing, err := s.repo.FindOrderSLA(ctx, o.OrderID)
	if err == nil {
		slog.InfoContext(ctx, "order already has an SLA row, no clock started", "orderId", o.OrderID, "status", existing.Status)
		return false, nil
	}
	if !errors.Is(err, domain.ErrNotFound) {
		return false, err
	}
	partyType, err := s.customers.PartyType(ctx, o.CustomerID)
	if errors.Is(err, domain.ErrNotFound) {
		return false, fmt.Errorf("%w: customer %s is unknown to Customer Management", domain.ErrUnclassifiedCustomer, o.CustomerID)
	}
	if err != nil {
		return false, s.keepPending(ctx, o, err)
	}
	b2b, err := domain.IsB2B(partyType)
	if err != nil {
		return false, fmt.Errorf("%w: customer %s has party type %q", err, o.CustomerID, partyType)
	}
	if !b2b {
		slog.InfoContext(ctx, "order is not B2B, no SLA clock", "orderId", o.OrderID, "customerId", o.CustomerID)
		return false, nil
	}
	clock, err := domain.NewOrderSLA(o, s.now(), s.rules)
	if err != nil {
		return false, err
	}
	inserted, err := s.create(ctx, clock)
	if err != nil {
		return false, err
	}
	if inserted {
		slog.InfoContext(ctx, "order SLA clock started", "orderId", o.OrderID, "customerId", o.CustomerID, "dueDate", clock.DueAt)
	}
	return inserted, nil
}

func (s *OrderSLA) create(ctx context.Context, clock domain.OrderSLA) (bool, error) {
	var inserted bool
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		var err error
		inserted, err = s.repo.CreateOrderSLA(ctx, clock)
		return err
	})
	return inserted, err
}

// keepPending stores the order as pending after a failed lookup.
func (s *OrderSLA) keepPending(ctx context.Context, o domain.PlacedOrder, lookupErr error) error {
	if _, err := s.create(ctx, domain.NewPendingOrderSLA(o, s.now())); err != nil {
		return err
	}
	slog.WarnContext(ctx, "customer lookup failed, order SLA start is retried", "orderId", o.OrderID,
		"customerId", o.CustomerID, "error", lookupErr)
	return nil
}

// StartPending retries the lookup of every pending order that is due (100 per tick, oldest
// first) and returns how many clocks it opened. Each order is claimed first, in a short
// transaction: SKIP LOCKED, and the next attempt moves to the end of a lease
// (domain.OrderLookupClaimLease), so of any number of replicas only the one that claimed the row
// makes the Customer Management call. The lookup then runs outside any transaction (it is an RPC);
// the row is locked again SKIP LOCKED and checked to be still the caller's claim, so a fulfilment
// that holds it wins and a row is decided once. The outcome: B2B opens the clock, due from when
// the order was placed; B2C ends the row (not_b2b); an unknown customer or party type ends it
// (unclassified, logged at error: the order has no clock); a failed lookup schedules the next
// attempt with a longer delay. An order that was fulfilled or cancelled meanwhile is already
// closed and is not listed again.
func (s *OrderSLA) StartPending(ctx context.Context) (int, error) {
	now := s.now()
	pending, err := s.repo.ListPendingOrders(ctx, now, breachBatch)
	if err != nil {
		return 0, err
	}
	started := 0
	var errs []error
	for _, p := range pending {
		claimed, ok, err := s.claim(ctx, p.ID)
		if err == nil && ok {
			partyType, lookupErr := s.customers.PartyType(ctx, claimed.CustomerID)
			var opened bool
			if opened, err = s.decide(ctx, claimed.ID, *claimed.NextAttemptAt, partyType, lookupErr); err == nil && opened {
				started++
			}
		}
		if err != nil {
			slog.ErrorContext(ctx, "failed to start a pending order SLA", "orderSlaId", p.ID, "error", err)
			errs = append(errs, err)
		}
	}
	return started, errors.Join(errs...)
}

// claim takes the pending order for this replica's lookup; ok is false when another replica, a
// fulfilment or an earlier tick got there first. The clock is read per row: the lookups of a tick
// run one after the other and can be slow, so a lease taken from the tick start would already be
// over for the later rows.
func (s *OrderSLA) claim(ctx context.Context, id string) (claimed domain.OrderSLA, ok bool, err error) {
	now := s.now()
	// Postgres keeps microseconds: the claim is compared for equality when the row is locked again.
	until := now.Add(domain.OrderLookupClaimLease).UTC().Truncate(time.Microsecond)
	err = s.tm.Run(ctx, func(ctx context.Context) error {
		var err error
		claimed, err = s.repo.ClaimPendingOrder(ctx, id, now, until)
		return err
	})
	if errors.Is(err, domain.ErrNotFound) {
		return domain.OrderSLA{}, false, nil
	}
	return claimed, err == nil, err
}

func (s *OrderSLA) decide(ctx context.Context, id string, claimedUntil time.Time, partyType string, lookupErr error) (bool, error) {
	opened := false
	now := s.now() // after the lookup: the retry delay and the end time count from the decision
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		clock, err := s.repo.LockPendingOrder(ctx, id, claimedUntil)
		if errors.Is(err, domain.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		switch b2b, classErr := domain.IsB2B(partyType); {
		case errors.Is(lookupErr, domain.ErrNotFound) || (lookupErr == nil && classErr != nil):
			slog.ErrorContext(ctx, "pending order cannot be classified, no SLA clock", "orderId", clock.OrderID, "customerId", clock.CustomerID)
			clock.Resolve(domain.OrderSLAUnclassified, now) // clears the id: the log is its only trace
		case lookupErr != nil:
			clock.Defer(now)
			slog.WarnContext(ctx, "customer lookup failed again, order SLA start is retried", "orderId", clock.OrderID,
				"attempts", clock.Attempts, "nextAttempt", clock.NextAttemptAt, "error", lookupErr)
		case !b2b:
			clock.Resolve(domain.OrderSLANotB2B, now)
		default:
			if opened, err = clock.Activate(s.rules, now); err != nil {
				return err
			}
			slog.InfoContext(ctx, "order SLA clock started", "orderId", clock.OrderID, "customerId", clock.CustomerID, "dueDate", clock.DueAt)
		}
		return s.repo.SaveOrderSLAClassification(ctx, clock)
	})
	return opened, err
}

// PendingStarts is the SLAMonitor of the pending order starts (StartPending), run by the same
// tick as the breach monitors. It reports no breaches: a started clock is logged by StartPending.
type PendingStarts struct{ svc *OrderSLA }

var _ ports.SLAMonitor = PendingStarts{}

// NewPendingStarts returns the monitor of svc's pending orders.
func NewPendingStarts(svc *OrderSLA) PendingStarts { return PendingStarts{svc: svc} }

// BreachOverdue retries the pending orders and returns 0: it breaches nothing.
func (p PendingStarts) BreachOverdue(ctx context.Context) (int, error) {
	_, err := p.svc.StartPending(ctx)
	return 0, err
}

// EndOrderClock ends the order's clock under its row lock, so it takes turns with the monitor: a
// fulfilment that holds the row wins and the monitor then finds the clock no longer open. An order
// with no row (B2C, or a created event not processed yet: out-of-order delivery, or its customer
// lookup is still being retried) gets a tombstone, a closed row the unique order id protects, so
// the created event that follows starts no clock for an order that is already over; if the
// created event wins the race for the row, the clock it started is closed instead.
func (s *OrderSLA) EndOrderClock(ctx context.Context, orderID, status string) (bool, error) {
	if !domain.IsCanonicalUUID(orderID) {
		return false, fmt.Errorf("%w: orderId must be a canonical UUID", domain.ErrInvalidRequest)
	}
	ended := false
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		clock, err := s.lockOrTombstone(ctx, orderID, status)
		if err != nil || clock == nil {
			return err
		}
		if !clock.Close(status, s.now()) {
			return nil
		}
		ended = true
		return s.repo.SaveOrderSLAClose(ctx, *clock)
	})
	if err != nil {
		return false, err
	}
	if ended {
		slog.InfoContext(ctx, "order SLA clock ended", "orderId", orderID, "status", status)
	}
	return ended, nil
}

// lockOrTombstone locks the order's row. With none it records the tombstone and returns nil (the
// order has nothing to close); if a clock appeared between the lock and the insert it locks that.
func (s *OrderSLA) lockOrTombstone(ctx context.Context, orderID, status string) (*domain.OrderSLA, error) {
	clock, err := s.repo.LockOrderSLA(ctx, orderID)
	if errors.Is(err, domain.ErrNotFound) {
		inserted, cerr := s.repo.CreateOrderSLA(ctx, domain.NewOrderTombstone(orderID, status, s.now()))
		if cerr != nil {
			return nil, cerr
		}
		if inserted {
			slog.InfoContext(ctx, "order ended before it was seen placed, tombstone recorded", "orderId", orderID, "status", status)
			return nil, nil
		}
		clock, err = s.repo.LockOrderSLA(ctx, orderID)
	}
	if err != nil {
		return nil, err
	}
	return &clock, nil
}

// BreachOverdue marks every open clock whose due date passed as breached and records
// evt.order.sla.breached in the same transaction, like the ticket clock: each clock is locked FOR
// UPDATE SKIP LOCKED and re-checked, so a fulfilment that holds the row wins and a row another
// replica holds is left to it, and a marked clock is not selected again.
func (s *OrderSLA) BreachOverdue(ctx context.Context) (int, error) {
	now := s.now()
	ids, err := s.repo.ListOverdueOrders(ctx, now, breachBatch)
	if err != nil {
		return 0, err
	}
	breached := 0
	var firstErr error
	for _, id := range ids {
		done, err := s.breach(ctx, id, now)
		if err != nil {
			slog.ErrorContext(ctx, "failed to mark an order SLA breached", "orderSlaId", id, "error", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if done {
			breached++
		}
	}
	return breached, firstErr
}

func (s *OrderSLA) breach(ctx context.Context, id string, now time.Time) (bool, error) {
	done := false
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		clock, err := s.repo.LockOverdueOrder(ctx, id, now)
		if errors.Is(err, domain.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if !clock.MarkBreached(now) {
			return nil
		}
		if err := s.repo.SaveOrderSLABreach(ctx, clock); err != nil {
			return err
		}
		if err := s.pub.PublishOrderSLABreached(ctx, clock); err != nil {
			return err
		}
		slog.WarnContext(ctx, "B2B order breached its SLA", "orderId", clock.OrderID, "customerId", clock.CustomerID, "dueDate", clock.DueAt)
		done = true
		return nil
	})
	return done, err
}

// Monitors runs several SLA monitors as one: every one is tried, the counts add up and the errors
// are joined.
type Monitors []ports.SLAMonitor

var _ ports.SLAMonitor = Monitors(nil)

// BreachOverdue calls every monitor.
func (m Monitors) BreachOverdue(ctx context.Context) (int, error) {
	total := 0
	var errs []error
	for _, mon := range m {
		n, err := mon.BreachOverdue(ctx)
		total += n
		errs = append(errs, err)
	}
	return total, errors.Join(errs...)
}
