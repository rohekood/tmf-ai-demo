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
// redelivered event starts nothing, and an ended clock is never reopened by one.
func (s *OrderSLA) StartOrderClock(ctx context.Context, o domain.PlacedOrder) (bool, error) {
	if err := o.Validate(); err != nil {
		return false, err
	}
	if o.CustomerID == "" {
		slog.InfoContext(ctx, "order has no customer, no SLA clock", "orderId", o.OrderID)
		return false, nil
	}
	partyType, err := s.customers.PartyType(ctx, o.CustomerID)
	if errors.Is(err, domain.ErrNotFound) {
		return false, fmt.Errorf("%w: customer %s is unknown to Customer Management", domain.ErrUnclassifiedCustomer, o.CustomerID)
	}
	if err != nil {
		return false, err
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
	var inserted bool
	err = s.tm.Run(ctx, func(ctx context.Context) error {
		var err error
		inserted, err = s.repo.CreateOrderSLA(ctx, clock)
		return err
	})
	if err != nil {
		return false, err
	}
	if inserted {
		slog.InfoContext(ctx, "order SLA clock started", "orderId", o.OrderID, "customerId", o.CustomerID, "dueDate", clock.DueAt)
	}
	return inserted, nil
}

// EndOrderClock ends the order's clock under its row lock, so it takes turns with the monitor: a
// fulfilment that holds the row wins and the monitor then finds the clock no longer open.
func (s *OrderSLA) EndOrderClock(ctx context.Context, orderID, status string) (bool, error) {
	if !domain.IsCanonicalUUID(orderID) {
		return false, fmt.Errorf("%w: orderId must be a canonical UUID", domain.ErrInvalidRequest)
	}
	ended := false
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		clock, err := s.repo.LockOrderSLA(ctx, orderID)
		if errors.Is(err, domain.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if !clock.Close(status, s.now()) {
			return nil
		}
		ended = true
		return s.repo.SaveOrderSLAClose(ctx, clock)
	})
	if err != nil {
		return false, err
	}
	if ended {
		slog.InfoContext(ctx, "order SLA clock ended", "orderId", orderID, "status", status)
	}
	return ended, nil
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
