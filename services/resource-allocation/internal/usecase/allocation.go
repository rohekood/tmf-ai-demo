// Package usecase implements the Resource Allocation use cases.
package usecase

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"tmf/services/resource-allocation/internal/core/domain"
	"tmf/services/resource-allocation/internal/core/ports"
)

// Service implements ports.Allocation.
type Service struct {
	repo ports.Repository
	tm   ports.TransactionManager
	pub  ports.EventPublisher
	// inv is the network inventory of record, which holds the pools; admin its pool
	// administration, nil when the inventory offers none.
	inv   ports.Inventory
	admin ports.PoolAdmin
	now   func() time.Time

	// lowPools remembers per pool whether the capacity alert has fired and the pool has not
	// recovered since (see warnWhenLow). In memory, so per replica.
	// reads numbers the pool reads of warnWhenLow and applied holds, per pool, the number of the
	// read whose state lowPools has: a read that ends after a younger one was applied is stale
	// and is dropped, so interleaved calls cannot flip the state back.
	mu       sync.Mutex
	lowPools map[string]bool
	reads    uint64
	applied  map[string]uint64

	// budget bounds all attempts of one CreateOrder allocation (waits included).
	budget time.Duration
	// invTimeout bounds each call to the network inventory.
	invTimeout time.Duration
}

// Option configures a Service.
type Option func(*Service)

// WithClock replaces the clock, for tests.
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// WithContentionBudget replaces the total time CreateOrder may spend on allocation attempts.
func WithContentionBudget(d time.Duration) Option { return func(s *Service) { s.budget = d } }

// WithInventoryTimeout replaces the deadline of each call to the network inventory.
func WithInventoryTimeout(d time.Duration) Option { return func(s *Service) { s.invTimeout = d } }

// WithPoolAdmin enables the pool administration (the pool API's resource list, add and retire)
// over the inventory's own administration; without it those use cases answer
// domain.ErrNotSupported.
func WithPoolAdmin(a ports.PoolAdmin) Option { return func(s *Service) { s.admin = a } }

// New returns the service over its repository, transaction manager, event publisher and the
// network inventory.
func New(repo ports.Repository, tm ports.TransactionManager, pub ports.EventPublisher, inv ports.Inventory, opts ...Option) *Service {
	s := &Service{repo: repo, tm: tm, pub: pub, inv: inv, now: time.Now, lowPools: map[string]bool{}, applied: map[string]uint64{}, budget: DefaultContentionBudget, invTimeout: DefaultInventoryTimeout}
	for _, o := range opts {
		o(s)
	}
	return s
}

var _ ports.Allocation = (*Service)(nil)

// DefaultContentionBudget is the total time the allocation attempts of one order may take, waits
// for contending transactions included. It is below the 30s message timeout of the command
// consumer, so the use case ends the retrying itself (ErrAllocationContended, rollback done)
// before the context of the delivery expires.
const DefaultContentionBudget = 20 * time.Second

// DefaultInventoryTimeout is the deadline of one call to the network inventory (a Reserve or a
// Release) made inside the order's database transaction, which the call keeps open: the bound
// stops a slow or hung inventory from holding a database connection and the order's row locks
// for ever. It is a recommendation (docs/interfaces/external/network-inventory.md section 5); the
// whole allocation stays within DefaultContentionBudget.
const DefaultInventoryTimeout = 10 * time.Second

// maxAttempts is how often CreateOrder runs the allocation transaction when it is the victim of a
// deadlock between waiting allocations (or a wait times out). Each attempt starts from nothing (the
// transaction rolled back), and the contender that won has ended or is about to.
const maxAttempts = 3

// CreateOrder allocates one resource per order item, all or nothing, and records the order with
// its completed (or failed) event in the same transaction. The external id is unique: a repeated
// request returns the stored order and allocates nothing.
//
// When a pool has no free resource the allocations made so far roll back with the transaction and
// the order is stored in a second one as failed, holding nothing, so a redelivery of the command
// repeats nothing and the requester learns why from the failed event. That verdict is only given
// for a pool that is empty for good: a free resource that a concurrent transaction holds locked is
// waited for (Repository.Allocate), so a contender that rolls back never makes a failed order. A
// wait that deadlocks or times out runs the whole transaction again, up to maxAttempts times, and
// then returns the error (no failed order: the command is retried). All attempts together stay
// within the contention budget (20s by default, under the consumer's 30s message timeout).
//
// The resources come from the network inventory (ports.Inventory), one Reserve per item inside
// the transaction, each under its own deadline. An external inventory cannot commit with the
// order's transaction, so a reservation can outlive the transaction that rolls back. The reserved
// keys are the items' UIDs, which stay the same for the same external id: a retry after a failed
// commit or a timeout asks for the same reservations, which the inventory answers with the first
// ones, and an order that ends as failed releases every item's reservation (recordFailure). What
// remains is a reservation of a command that is never retried: docs/interfaces/external/network-inventory.md
// section 4 names that gap.
func (s *Service) CreateOrder(ctx context.Context, r domain.OrderRequest) (domain.Order, bool, error) {
	if err := r.Validate(); err != nil {
		return domain.Order{}, false, err
	}
	if err := s.checkSpecifications(ctx, r); err != nil {
		return domain.Order{}, false, err
	}
	now := s.now().UTC()
	var order domain.Order
	var created bool
	failedAt := 0
	var err error
	budget, cancel := context.WithTimeout(ctx, s.budget)
	defer cancel()
	for attempt := 1; ; attempt++ {
		order = domain.NewOrder(r, now) // fresh each attempt: no allocation of a rolled back one
		err = s.tm.Run(budget, func(ctx context.Context) error {
			stored, inserted, err := s.repo.CreateOrder(ctx, order)
			if err != nil {
				return err
			}
			order, created = stored, inserted
			if !inserted {
				return nil
			}
			for i, it := range order.Items {
				a, err := s.reserve(ctx, domain.ReserveRequest{Key: it.UID, SpecificationID: it.SpecificationID, Reference: r.ExternalID})
				if err != nil {
					failedAt = i
					return err
				}
				if err := s.repo.SaveAllocation(ctx, it.UID, a); err != nil {
					return err
				}
				order.Items[i].Resource = &a
			}
			return s.pub.PublishOrderCompleted(ctx, order)
		})
		if budget.Err() != nil && ctx.Err() == nil && err != nil && !errors.Is(err, domain.ErrPoolExhausted) {
			// Only the budget ran out, not the delivery: a lost wait, not a broken command. An
			// inventory that did not answer is the truer cause when the two expire together (the
			// hung call spent the budget), so it keeps its own error and is not recast as contention.
			if !errors.Is(err, domain.ErrAllocationContended) && !errors.Is(err, domain.ErrInventoryUnavailable) {
				err = fmt.Errorf("%w: allocation budget of %s spent: %w", domain.ErrAllocationContended, s.budget, err)
			}
			break
		}
		if !errors.Is(err, domain.ErrAllocationContended) || attempt == maxAttempts {
			break
		}
		slog.WarnContext(ctx, "allocation contended, retrying the order", "externalId", r.ExternalID, "attempt", attempt)
	}
	switch {
	case errors.Is(err, domain.ErrPoolExhausted):
		return s.recordFailure(ctx, r, failedAt, now)
	case err != nil:
		return domain.Order{}, false, err
	}
	if created {
		slog.InfoContext(ctx, "resources allocated", "orderId", order.ID, "externalId", order.ExternalID, "items", len(order.Items))
		if order.State == domain.StateCompleted {
			s.warnWhenLow(ctx, order.Items)
		}
	} else {
		slog.InfoContext(ctx, "resource order already stored for the external id", "orderId", order.ID, "externalId", order.ExternalID, "state", order.State)
	}
	return order, created, nil
}

// inventoryCall runs one call to the network inventory under its own deadline. When that deadline
// (and not the caller's context) is what ended the call, the error is wrapped as
// domain.ErrInventoryUnavailable, so the logs and the REST answer tell an inventory that did not
// answer from a caller that gave up; the context's error stays in the chain.
func inventoryCall[T any](ctx context.Context, timeout time.Duration, call func(context.Context) (T, error)) (T, error) {
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	v, err := call(callCtx)
	if err != nil && ctx.Err() == nil && errors.Is(callCtx.Err(), context.DeadlineExceeded) && errors.Is(err, context.DeadlineExceeded) {
		slog.WarnContext(ctx, "network inventory did not answer within its deadline", "timeout", timeout)
		err = fmt.Errorf("%w: no answer within %s: %w", domain.ErrInventoryUnavailable, timeout, err)
	}
	return v, err
}

// reserve is one Reserve of the inventory under its deadline.
func (s *Service) reserve(ctx context.Context, r domain.ReserveRequest) (domain.Allocation, error) {
	return inventoryCall(ctx, s.invTimeout, func(c context.Context) (domain.Allocation, error) { return s.inv.Reserve(c, r) })
}

// pools is one read of every pool under the same deadline as the writes: a hung provider holds a
// consumer or an HTTP request no longer than a Reserve would.
func (s *Service) pools(ctx context.Context) ([]domain.Pool, error) {
	return inventoryCall(ctx, s.invTimeout, s.inv.Pools)
}

// pool is one read of the pool of a specification, under the deadline.
func (s *Service) pool(ctx context.Context, specificationID string) (domain.Pool, error) {
	return inventoryCall(ctx, s.invTimeout, func(c context.Context) (domain.Pool, error) { return s.inv.Pool(c, specificationID) })
}

// release is one Release of the inventory under its deadline.
func (s *Service) release(ctx context.Context, keys []string) error {
	_, err := inventoryCall(ctx, s.invTimeout, func(c context.Context) (struct{}, error) { return struct{}{}, s.inv.Release(c, keys) })
	return err
}

// checkSpecifications refuses an order item whose specification is not in the catalog.
func (s *Service) checkSpecifications(ctx context.Context, r domain.OrderRequest) error {
	specs, err := s.repo.ListSpecifications(ctx)
	if err != nil {
		return err
	}
	known := make(map[string]bool, len(specs))
	for _, sp := range specs {
		known[sp.ID] = true
	}
	for _, it := range r.Items {
		if !known[it.SpecificationID] {
			return fmt.Errorf("%w: resource specification %q is not in the catalog", domain.ErrInvalidRequest, it.SpecificationID)
		}
	}
	return nil
}

// recordFailure stores the order as failed (the item at failedAt found its pool empty) with its
// event. The external id may meanwhile have been stored by a concurrent request: that order wins.
func (s *Service) recordFailure(ctx context.Context, r domain.OrderRequest, failedAt int, now time.Time) (domain.Order, bool, error) {
	order := domain.NewOrder(r, now)
	order.Fail(failedAt, domain.ExhaustedReason(r.Items[failedAt].SpecificationID), now)
	var created bool
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		stored, inserted, err := s.repo.CreateOrder(ctx, order)
		if err != nil {
			return err
		}
		order, created = stored, inserted
		if !inserted {
			return nil
		}
		// The items before the one that found its pool empty may hold reservations the rolled
		// back transaction could not take with it (an external inventory): give every item's back.
		// Only the transaction that stored the failed order does, so it never frees what a
		// concurrent request for the same external id completed.
		if err := s.release(ctx, itemUIDs(order)); err != nil {
			return err
		}
		return s.pub.PublishOrderFailed(ctx, order)
	})
	if err != nil {
		return domain.Order{}, false, err
	}
	slog.WarnContext(ctx, "resource order failed: pool exhausted", "orderId", order.ID, "externalId", order.ExternalID, "reason", order.Reason)
	return order, created, nil
}

func itemUIDs(o domain.Order) []string {
	uids := make([]string, len(o.Items))
	for i, it := range o.Items {
		uids[i] = it.UID
	}
	return uids
}

// CancelOrder gives resources back: those of the order items the request names (the TMF652
// delete action, a partial cancellation), or every one the order still holds when it names none.
// Under the order's row lock, so a cancellation and an item's deletion take turns and the second
// finds what the first released already released: an item that is not completed holds nothing
// (it failed, or was released), so it is left as it is, with no inventory call and no event, and
// a request that releases nothing is idempotent. The order stays completed while another item
// holds a resource and becomes cancelled when none does. An item the order does not have is
// domain.ErrNotFound, and nothing is released (the request is all or nothing).
//
// The cancelled event carries the items this call released, not the whole order, whatever the
// state of the order: a consumer retires exactly those resources (docs/ARCHITECTURE.md s.4).
func (s *Service) CancelOrder(ctx context.Context, r domain.CancelRequest) (domain.Order, error) {
	if err := r.Validate(); err != nil {
		return domain.Order{}, err
	}
	var order domain.Order
	var released []domain.OrderItem
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		var err error
		released = nil
		if order, err = s.repo.FindOrder(ctx, r.Order, true); err != nil {
			return err
		}
		for _, id := range r.ItemIDs() {
			if !order.HasItem(id) {
				return fmt.Errorf("%w: order %s has no item %q", domain.ErrNotFound, order.ID, id)
			}
		}
		if order.State != domain.StateCompleted {
			return nil
		}
		if released = order.Release(r.ItemIDs(), r.Reason, s.now()); len(released) == 0 {
			return nil
		}
		// Release first: it is idempotent, so when the commit fails after an external inventory
		// gave the resources back, the retried command releases them again and stores the state.
		if err := s.release(ctx, itemUIDs(domain.Order{Items: released})); err != nil {
			return err
		}
		if err := s.repo.StoreRelease(ctx, order, released); err != nil {
			return err
		}
		return s.pub.PublishOrderCancelled(ctx, releaseEvent(order, released, r.Reason))
	})
	if err != nil {
		return domain.Order{}, err
	}
	if len(released) > 0 {
		slog.InfoContext(ctx, "resource order items released", "orderId", order.ID, "externalId", order.ExternalID, "state", order.State, "items", len(released))
		s.warnWhenLow(ctx, released) // only to re-arm the alert of a pool the release lifted
	}
	return order, nil
}

// releaseEvent is the order as its cancelled event shows it: its state after the release, the
// items this release gave back and when and why that was (the order's own cancellation fields stay
// empty while it is still completed).
func releaseEvent(o domain.Order, released []domain.OrderItem, reason string) domain.Order {
	o.Items, o.CancellationReason, o.CancelledAt = released, reason, released[0].CancelledAt
	return o
}

func (s *Service) GetOrder(ctx context.Context, id string) (domain.Order, error) {
	return s.repo.FindOrder(ctx, domain.OrderRef{ID: id}, false)
}

func (s *Service) ListOrders(ctx context.Context, f domain.OrderFilter) ([]domain.Order, int64, error) {
	return s.repo.ListOrders(ctx, f)
}

func (s *Service) ListSpecifications(ctx context.Context) ([]domain.Specification, error) {
	return s.repo.ListSpecifications(ctx)
}

func (s *Service) GetSpecification(ctx context.Context, id string) (domain.Specification, error) {
	return s.repo.GetSpecification(ctx, id)
}

func (s *Service) ListPools(ctx context.Context) ([]domain.Pool, error) { return s.pools(ctx) }

func (s *Service) GetPool(ctx context.Context, specificationID string) (domain.Pool, error) {
	return s.pool(ctx, specificationID)
}

// errNoAdmin is what the pool administration answers when the inventory offers none.
var errNoAdmin = fmt.Errorf("%w: the pools are administered in the network inventory of record", domain.ErrNotSupported)

func (s *Service) ListPoolResources(ctx context.Context, specificationID string, f domain.PoolResourceFilter) ([]domain.PoolResource, int64, error) {
	if err := f.Validate(); err != nil {
		return nil, 0, err
	}
	if s.admin == nil {
		return nil, 0, errNoAdmin
	}
	if _, err := s.repo.GetSpecification(ctx, specificationID); err != nil {
		return nil, 0, err
	}
	return s.admin.ListPoolResources(ctx, specificationID, f)
}

// AddPoolResource puts a resource in a pool: a new one, or a retired one of the same value back in
// service. The specification must be in the catalog; a value that is in the pool already is an
// ErrConflict.
func (s *Service) AddPoolResource(ctx context.Context, specificationID, value string) (domain.PoolResource, error) {
	if s.admin == nil {
		return domain.PoolResource{}, errNoAdmin
	}
	value, err := domain.ValidateResourceValue(value)
	if err != nil {
		return domain.PoolResource{}, err
	}
	if _, err := s.repo.GetSpecification(ctx, specificationID); err != nil {
		return domain.PoolResource{}, err
	}
	var res domain.PoolResource
	err = s.tm.Run(ctx, func(ctx context.Context) error {
		var err error
		res, err = s.admin.AddPoolResource(ctx, specificationID, value)
		return err
	})
	if err != nil {
		return domain.PoolResource{}, err
	}
	slog.InfoContext(ctx, "pool resource added", "specification", specificationID, "resourceId", res.ID, "value", res.Value)
	s.warnWhenLow(ctx, []domain.OrderItem{{SpecificationID: specificationID}})
	return res, nil
}

// RetirePoolResource takes a resource out of service: it is never allocated again, also when an
// order holds it now (that order keeps it until it is cancelled). Retiring a retired resource
// changes nothing.
func (s *Service) RetirePoolResource(ctx context.Context, specificationID, id string) (domain.PoolResource, error) {
	if s.admin == nil {
		return domain.PoolResource{}, errNoAdmin
	}
	var res domain.PoolResource
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		var err error
		res, err = s.admin.RetirePoolResource(ctx, specificationID, id, s.now().UTC())
		return err
	})
	if err != nil {
		return domain.PoolResource{}, err
	}
	slog.InfoContext(ctx, "pool resource retired", "specification", specificationID, "resourceId", res.ID, "value", res.Value, "allocated", res.Allocated)
	s.warnWhenLow(ctx, []domain.OrderItem{{SpecificationID: specificationID}})
	return res, nil
}

// warnWhenLow is the capacity alert: it logs one warning ("resource pool low", with the capacity
// and the threshold) when a pool of the items is found at or below domain.LowCapacityPercent free
// after having been above it (or unseen), not on every later call while it stays low, so a busy
// low pool does not flood the log. A pool found above the threshold re-arms the alert, which is
// why cancellations and additions call it too. The state is in memory: each replica warns once per
// crossing it observes (a read that ends after a younger read of the pool was applied is dropped
// as stale, so concurrent calls cannot store an outdated state), and a restarted replica warns once for a pool that is already low. It runs
// after the commit and never fails the request: a pool that cannot be read is logged at debug
// level and skipped.
func (s *Service) warnWhenLow(ctx context.Context, items []domain.OrderItem) {
	seen := map[string]bool{}
	for _, it := range items {
		if seen[it.SpecificationID] {
			continue
		}
		seen[it.SpecificationID] = true
		s.mu.Lock()
		s.reads++
		ticket := s.reads // taken before the read: the order in which the reads began
		s.mu.Unlock()
		pool, err := s.pool(ctx, it.SpecificationID)
		if err != nil {
			slog.DebugContext(ctx, "pool capacity not checked", "specification", it.SpecificationID, "error", err)
			continue
		}
		s.mu.Lock()
		fresh := ticket > s.applied[it.SpecificationID]
		crossed := fresh && pool.Low() && !s.lowPools[it.SpecificationID]
		if fresh {
			s.applied[it.SpecificationID] = ticket
			s.lowPools[it.SpecificationID] = pool.Low()
		}
		s.mu.Unlock()
		if crossed {
			slog.WarnContext(ctx, "resource pool low", "specification", pool.SpecificationID,
				"total", pool.Total, "allocated", pool.Allocated, "available", pool.Available(),
				"thresholdPercent", domain.LowCapacityPercent)
		}
	}
}

var _ ports.CheckoutCapacity = (*Service)(nil)

// CheckCapacity is the checkout capacity check: it reads the pools once (a plain aggregate read,
// no lock, so a contended pool is not waited for) and judges them against domain.CheckoutPlan.
// Nothing is held or stored: the real allocation is requested after checkout, per RFS.
func (s *Service) CheckCapacity(ctx context.Context) (domain.CapacityVerdict, error) {
	pools, err := s.pools(ctx)
	if err != nil {
		return domain.CapacityVerdict{}, err
	}
	return domain.CheckCapacity(pools), nil
}

var _ ports.PoolCapacity = (*Service)(nil)

// PoolCapacity is the capacity query: the pool of the resource type's specification, read once
// without a lock. The location of the query is not a dimension of the pools, so it is not here.
func (s *Service) PoolCapacity(ctx context.Context, resourceType string) (domain.Capacity, error) {
	id, ok := domain.SpecificationForResourceType(resourceType)
	if !ok {
		return domain.Capacity{}, nil
	}
	pool, err := s.pool(ctx, id)
	if errors.Is(err, domain.ErrNotFound) {
		return domain.Capacity{}, nil
	}
	if err != nil {
		return domain.Capacity{}, err
	}
	return domain.CapacityOf(pool), nil
}
