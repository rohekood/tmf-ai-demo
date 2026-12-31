// Package ports declares what the use cases need from the outside and what they offer the adapters.
package ports

import (
	"context"
	"time"

	"tmf/services/resource-allocation/internal/core/domain"
)

// Repository stores the catalog and the orders. Every write takes the context's transaction
// (TransactionManager.Run), so the audit trigger records who changed what. The pools are not here:
// they are the network inventory's (Inventory).
type Repository interface {
	ListSpecifications(ctx context.Context) ([]domain.Specification, error)
	GetSpecification(ctx context.Context, id string) (domain.Specification, error)

	// CreateOrder stores the order and its items unless the external id already has an order, and
	// returns the stored one (the existing order, with its allocations, when it was not inserted)
	// with whether it was inserted.
	CreateOrder(ctx context.Context, o domain.Order) (stored domain.Order, inserted bool, err error)
	// SaveAllocation records on the stored order item (by its UID) the resource the network
	// inventory reserved for it, so the order shows it without asking the inventory again.
	SaveAllocation(ctx context.Context, itemUID string, a domain.Allocation) error
	// FindOrder returns the order by id or external id; forUpdate locks its row until the
	// transaction ends, so concurrent cancellations of it take turns.
	FindOrder(ctx context.Context, ref domain.OrderRef, forUpdate bool) (domain.Order, error)
	// StoreRelease stores the release of the items (domain.Order.Release) and the resulting state
	// of o: the released items become cancelled, the order completed or, when none holds a
	// resource any more, cancelled. domain.ErrConflict when one of the items is not completed.
	// The resources come back through Inventory.Release.
	StoreRelease(ctx context.Context, o domain.Order, released []domain.OrderItem) error
	ListOrders(ctx context.Context, f domain.OrderFilter) ([]domain.Order, int64, error)
}

// Inventory is the network inventory of record: the system that knows the pools of allocatable
// network resources (access ports, VLAN ids, ONTs), how many are free, and that hands one out and
// takes it back. In production it is an external OSS system; the stand-in
// (internal/adapter/inventory/standin) is the service's own tables, for tests and staging. The
// contract every adapter keeps is docs/interfaces/external/network-inventory.md, and
// inventorycontract.Check is its test.
//
// The use case calls Reserve and Release inside the order's database transaction, each under a
// deadline (usecase.DefaultInventoryTimeout); an adapter must honour the context's cancellation
// and deadline.
type Inventory interface {
	// Pools reads the pool of every specification the inventory has one for. It is one read that
	// never waits for a reservation in progress (the checkout capacity check relies on it).
	Pools(ctx context.Context) ([]domain.Pool, error)
	// Pool reads the pool of a specification, domain.ErrNotFound when the inventory has none.
	Pool(ctx context.Context, specificationID string) (domain.Pool, error)

	// Reserve takes one free resource of the specification out of its pool for the key.
	// Idempotent on the key: a repeat returns the first reservation and takes nothing more.
	// domain.ErrPoolExhausted when no resource is free (definite: the order fails),
	// domain.ErrAllocationContended when a free-looking resource stayed busy (transient: the
	// order is retried), domain.ErrInvalidRequest for a request that fails Validate. Any other
	// error means the inventory could not be asked or did not answer: nothing is known about the
	// reservation, and the order is retried.
	Reserve(ctx context.Context, r domain.ReserveRequest) (domain.Allocation, error)
	// Release gives the reservations of the keys back to their pools. Idempotent: a key that
	// holds nothing (never reserved, or released already) is not an error.
	Release(ctx context.Context, keys []string) error
}

// PoolAdmin is the pool administration of an inventory that lets this service edit its pools: the
// stand-in does, an external inventory of record does not (its pools are changed in the OSS), and
// then the use cases answer domain.ErrNotSupported.
type PoolAdmin interface {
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
	// CancelOrder releases the resources the request names (every one the order still holds when it
	// names no item); a failed or cancelled order, and items released already, are left as they
	// are. domain.ErrNotFound for an unknown order or an item the order does not have.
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
