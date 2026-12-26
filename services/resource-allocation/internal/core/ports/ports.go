// Package ports declares what the use cases need from the outside and what they offer the adapters.
package ports

import (
	"context"
	"time"

	"tmf/services/resource-allocation/internal/core/domain"
)

// Repository stores the catalog, the pools and the orders. Every write takes the context's
// transaction (TransactionManager.Run), so the audit trigger records who changed what.
type Repository interface {
	ListSpecifications(ctx context.Context) ([]domain.Specification, error)
	GetSpecification(ctx context.Context, id string) (domain.Specification, error)
	ListPools(ctx context.Context) ([]domain.Pool, error)
	GetPool(ctx context.Context, specificationID string) (domain.Pool, error)

	// ListPoolResources returns the resources of the specification's pool (retired ones included),
	// oldest first, with the total number the filter selects.
	ListPoolResources(ctx context.Context, specificationID string, f domain.PoolResourceFilter) ([]domain.PoolResource, int64, error)
	// AddPoolResource puts a resource of the value in the specification's pool. A value that was
	// retired is put back in service (the same resource). domain.ErrConflict when the pool has it in
	// service already.
	AddPoolResource(ctx context.Context, specificationID, value string) (domain.PoolResource, error)
	// RetirePoolResource takes the resource out of service, now: it is never allocated again, also
	// when an order holds it at the moment (it stays held until that order releases it). Retiring a
	// retired resource changes nothing. domain.ErrNotFound when the pool has no such resource.
	RetirePoolResource(ctx context.Context, specificationID, id string, now time.Time) (domain.PoolResource, error)

	// CreateOrder stores the order and its items unless the external id already has an order, and
	// returns the stored one (the existing order, with its allocations, when it was not inserted)
	// with whether it was inserted.
	CreateOrder(ctx context.Context, o domain.Order) (stored domain.Order, inserted bool, err error)
	// Allocate takes the first free resource of the specification out of its pool for the order
	// item, atomically: two concurrent calls never get the same resource. It returns
	// domain.ErrPoolExhausted only when none is free and none is held by a transaction that may still
	// roll back (a free resource locked by a concurrent transaction is waited for), and
	// domain.ErrAllocationContended when that wait deadlocks or times out.
	Allocate(ctx context.Context, itemUID, specificationID string, now time.Time) (domain.Allocation, error)
	// FindOrder returns the order by id or external id; forUpdate locks its row until the
	// transaction ends, so concurrent cancellations of it take turns.
	FindOrder(ctx context.Context, ref domain.OrderRef, forUpdate bool) (domain.Order, error)
	// Release stores the cancelled state of o (domain.Order.Cancel) and frees its resources.
	Release(ctx context.Context, o domain.Order) error
	ListOrders(ctx context.Context, f domain.OrderFilter) ([]domain.Order, int64, error)
}

// TransactionManager runs fn in one database transaction.
type TransactionManager interface {
	Run(ctx context.Context, fn func(ctx context.Context) error) error
}

// EventPublisher records the order events. Every method must be called inside
// TransactionManager.Run: the event commits or rolls back with the state change.
type EventPublisher interface {
	PublishOrderCompleted(ctx context.Context, o domain.Order) error
	PublishOrderFailed(ctx context.Context, o domain.Order) error
	PublishOrderCancelled(ctx context.Context, o domain.Order) error
}

// Allocation is what the event handlers and the REST handlers call.
type Allocation interface {
	// CreateOrder allocates the resources of the request, once per external id: it reports whether
	// the order is new (false: the stored order of that external id is returned unchanged).
	CreateOrder(ctx context.Context, r domain.OrderRequest) (order domain.Order, created bool, err error)
	// CancelOrder releases the resources of a completed order; any other order is returned as is.
	CancelOrder(ctx context.Context, r domain.CancelRequest) (domain.Order, error)
	GetOrder(ctx context.Context, id string) (domain.Order, error)
	ListOrders(ctx context.Context, f domain.OrderFilter) ([]domain.Order, int64, error)
	ListSpecifications(ctx context.Context) ([]domain.Specification, error)
	GetSpecification(ctx context.Context, id string) (domain.Specification, error)
	ListPools(ctx context.Context) ([]domain.Pool, error)
	GetPool(ctx context.Context, specificationID string) (domain.Pool, error)

	// ListPoolResources lists the resources of a pool (domain.ErrNotFound for an unknown one).
	ListPoolResources(ctx context.Context, specificationID string, f domain.PoolResourceFilter) ([]domain.PoolResource, int64, error)
	// AddPoolResource adds a resource to a pool, domain.ErrConflict when it is in service already.
	AddPoolResource(ctx context.Context, specificationID, value string) (domain.PoolResource, error)
	// RetirePoolResource takes a resource out of service: it is never handed out again (idempotent).
	RetirePoolResource(ctx context.Context, specificationID, id string) (domain.PoolResource, error)
}

// CheckoutCapacity answers the checkout saga's capacity hold (cmd.inventory.resource.reserve).
type CheckoutCapacity interface {
	// CheckCapacity reads the pools of domain.CheckoutPlan and says which have no free resource.
	// It is one read without locks: it never waits for a contended pool, whatever its callers
	// hold.
	CheckCapacity(ctx context.Context) (domain.CapacityVerdict, error)
}

// PoolCapacity answers qualification's capacity query (query.inventory.resource.capacity).
type PoolCapacity interface {
	// PoolCapacity reads the pool that serves the resource type (domain.SpecificationForResourceType)
	// once, without locks. A type no pool serves, or a pool that does not exist, has no capacity:
	// the zero domain.Capacity, not an error.
	PoolCapacity(ctx context.Context, resourceType string) (domain.Capacity, error)
}
