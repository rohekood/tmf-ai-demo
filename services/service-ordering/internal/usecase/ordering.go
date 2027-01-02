// Package usecase implements the Service Ordering use cases.
package usecase

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"tmf/pkg/erasure"
	"tmf/services/service-ordering/internal/core/domain"
	"tmf/services/service-ordering/internal/core/ports"
)

// Service implements ports.Ordering.
type Service struct {
	repo ports.Repository
	tm   ports.TransactionManager
	pub  ports.EventPublisher
	now  func() time.Time
	// allocate makes a new order start fulfilment by requesting its resources (resource.go).
	allocate bool
	// guard tells whether a customer was erased, so an order that arrives after the erase is stored
	// anonymised (PERSONAL_DATA.md 4.5); nil: no customer is ever erased (tests).
	guard ports.ErasureGuard
}

// Option configures a Service.
type Option func(*Service)

// WithClock replaces the clock, for tests.
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// WithResourceAllocation makes CreateOrder start the fulfilment of a new order that has resource
// facing items: it moves the order to inProgress and requests one resource order per such item
// from Resource Allocation (resource.go). Without it the states are driven over REST only.
func WithResourceAllocation(enabled bool) Option { return func(s *Service) { s.allocate = enabled } }

// WithErasureGuard makes CreateOrder consult the tombstone ledger: an order for an erased customer
// is stored under a tombstone id, without the place id characteristics, and written as the system.
func WithErasureGuard(g ports.ErasureGuard) Option { return func(s *Service) { s.guard = g } }

// New returns the service over its repository, transaction manager and event publisher.
func New(repo ports.Repository, tm ports.TransactionManager, pub ports.EventPublisher, opts ...Option) *Service {
	s := &Service{repo: repo, tm: tm, pub: pub, now: time.Now}
	for _, o := range opts {
		o(s)
	}
	return s
}

var _ ports.Ordering = (*Service)(nil)

// CreateOrder stores the service order as acknowledged together with its state-changed event, in
// one transaction. The external id is unique: a repeated request returns the stored order, in
// whatever state it has reached by then, and records nothing.
func (s *Service) CreateOrder(ctx context.Context, r domain.OrderRequest) (domain.Order, bool, error) {
	if err := r.Validate(); err != nil {
		return domain.Order{}, false, err
	}
	r.CustomerID = domain.CanonicalCustomerID(r.CustomerID)
	var order domain.Order
	var created bool
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		// Takes turns with the cancel of the product order, which may have no order row to lock yet.
		if err := s.repo.LockExternalID(ctx, r.ExternalID); err != nil {
			return err
		}
		var err error
		if r, err = s.guardErased(ctx, r); err != nil {
			return err
		}
		order, created, err = s.repo.CreateOrder(ctx, domain.NewOrder(r, s.now()))
		if err != nil || !created {
			return err
		}
		// Announced with the order: a new add order that needs no pool resource is never started.
		order.NothingToFulfil = s.allocate && !order.IsTermination() && len(domain.PlanResourceRequests(order, s.now())) == 0
		if err := s.pub.PublishStateChanged(ctx, order, ""); err != nil {
			return err
		}
		cancelled, err := s.repo.ProductCancelled(ctx, order.ExternalID)
		if err != nil {
			return err
		}
		if cancelled {
			return s.cancelStillborn(ctx, &order)
		}
		if !s.allocate {
			return nil
		}
		if order.IsTermination() {
			order, err = s.startTermination(ctx, order)
			return err
		}
		order, err = s.startFulfilment(ctx, order)
		return err
	})
	if err != nil {
		return domain.Order{}, false, err
	}
	if created {
		slog.InfoContext(ctx, "service order acknowledged", "serviceOrderId", order.ID, "externalId", order.ExternalID, "items", len(order.Items))
	} else {
		slog.InfoContext(ctx, "service order already stored for the external id", "serviceOrderId", order.ID, "externalId", order.ExternalID, "state", order.State)
	}
	return order, created, nil
}

// guardErased is the late-write check of PERSONAL_DATA.md 4.5: a command or request for a customer
// who has been erased (the checkout saga was still running, or the command was redelivered) must not
// bring the id back, so the order is stored under a fresh tombstone id, without the place id
// characteristics, and written as the system, as the operational record of the network work.
func (s *Service) guardErased(ctx context.Context, r domain.OrderRequest) (domain.OrderRequest, error) {
	if s.guard == nil || r.CustomerID == "" {
		return r, nil
	}
	erased, err := s.guard.IsErased(ctx, r.CustomerID)
	if err != nil || !erased {
		return r, err
	}
	if err := s.guard.ActAsSystem(ctx); err != nil {
		return r, err
	}
	slog.InfoContext(ctx, "service order for an erased customer stored anonymised", "externalId", r.ExternalID)
	return r.Anonymised(erasure.NewTombstoneID()), nil
}

// cancelStillborn cancels the order just stored for a product order that was cancelled before the
// order existed (CancelForProductOrder recorded it): it is announced acknowledged and then
// cancelled, and asks Resource Allocation for nothing, so there is nothing to release.
func (s *Service) cancelStillborn(ctx context.Context, order *domain.Order) error {
	// An acknowledged order can always be cancelled, so the transition cannot be refused.
	_, _ = order.Transition(domain.StateCancelled, domain.CancellationReasonProductOrder, s.now())
	if err := s.repo.SaveTransition(ctx, *order); err != nil {
		return err
	}
	slog.InfoContext(ctx, "service order cancelled at creation: its product order was cancelled first", "serviceOrderId", order.ID, "externalId", order.ExternalID)
	return s.pub.PublishStateChanged(ctx, *order, domain.StateAcknowledged)
}

// Transition moves the order, under its row lock so two requests take turns, and records the
// state-changed event in the same transaction. A request for the state the order is in changes
// and announces nothing (idempotent); one the state machine forbids is domain.ErrInvalidTransition.
func (s *Service) Transition(ctx context.Context, r domain.TransitionRequest) (domain.Order, error) {
	if err := r.Validate(); err != nil {
		return domain.Order{}, err
	}
	var order domain.Order
	var previous string
	var changed bool
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		var err error
		if order, err = s.repo.FindOrder(ctx, r.Order, true); err != nil {
			return err
		}
		previous = order.State
		if changed, err = order.Transition(r.To, r.Reason, s.now()); err != nil || !changed {
			return err
		}
		if err := s.repo.SaveTransition(ctx, order); err != nil {
			return err
		}
		if err := s.pub.PublishStateChanged(ctx, order, previous); err != nil {
			return err
		}
		if order.State == domain.StateFailed || order.State == domain.StateCancelled {
			return s.giveBack(ctx, order.ID, r.Reason)
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, domain.ErrInvalidTransition) {
			// The order as read under the lock: a caller that treats the refusal as a fact (the product
			// order cancel of a final order) logs it without a second read.
			return order, err
		}
		return domain.Order{}, err
	}
	if changed {
		slog.InfoContext(ctx, "service order state changed", "serviceOrderId", order.ID, "externalId", order.ExternalID, "from", previous, "to", order.State)
	}
	return order, nil
}

func (s *Service) GetOrder(ctx context.Context, id string) (domain.Order, error) {
	return s.repo.FindOrder(ctx, domain.OrderRef{ID: id}, false)
}

func (s *Service) ListOrders(ctx context.Context, f domain.OrderFilter) ([]domain.Order, int64, error) {
	return s.repo.ListOrders(ctx, f)
}
