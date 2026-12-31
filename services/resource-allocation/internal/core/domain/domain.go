// Package domain is the model of Resource Allocation: the resource catalog (TMF634), the pools of
// allocatable resources (TMF685) and the resource orders that take a
// resource out of a pool and give it back (TMF652). It has no dependency on the database, the
// broker or HTTP.
package domain

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Errors the adapters map: ErrNotFound is a 404, ErrInvalidRequest a 400 (an invalid command is
// dead-lettered), ErrPoolExhausted the reason an order fails. ErrAllocationContended is no verdict
// on the pool: a resource looked free but stayed locked by a concurrent transaction (or the wait
// for it deadlocked or timed out), so the allocation is retried and never stored as a failure.
var (
	ErrNotFound       = errors.New("not found")
	ErrInvalidRequest = errors.New("invalid request")
	ErrPoolExhausted  = errors.New("pool exhausted")
	// ErrConflict is a 409: the resource to add is in the pool already.
	ErrConflict = errors.New("conflict")
	// ErrNotSupported is a 501: the network inventory in use does not offer the operation (the
	// pool administration belongs to the inventory of record when it is not the stand-in).
	ErrNotSupported = errors.New("not supported")

	ErrAllocationContended = errors.New("allocation contended")

	// ErrInventoryUnavailable is the network inventory not answering within the per-call
	// deadline. It is transient and no verdict on the pool (REST 504, the command is retried);
	// a caller's own cancel or deadline is not wrapped in it.
	ErrInventoryUnavailable = errors.New("network inventory unavailable")
)

// Routing keys. The commands are consumed from q.resource.allocation (bound to ex.domain.resource
// in scripts/rabbitmq/definitions.json); the events are published to the same exchange.
const (
	CmdResourceOrderCreate    = "cmd.resource.order.create"
	CmdResourceOrderCancel    = "cmd.resource.order.cancel"
	EvtResourceOrderCompleted = "evt.resource.order.completed"
	EvtResourceOrderFailed    = "evt.resource.order.failed"
	EvtResourceOrderCancelled = "evt.resource.order.cancelled"
)

// Resource order and order item states (TMF652): an order is completed when every resource was
// allocated, failed when one could not be (nothing is then held), and cancelled once a completed
// order gave its resources back.
const (
	StateCompleted = "completed"
	StateFailed    = "failed"
	StateCancelled = "cancelled"
)

// Order item actions. A resource order asks for resources with add. delete is the TMF652 action
// that gives one back: it is named by a cancellation (CancelRequest.Items), never stored on an
// item, which keeps the action it was ordered with (add).
const (
	ActionAdd    = "add"
	ActionDelete = "delete"
)

// Resource types of the catalog.
const (
	TypePort = "port"
	TypeVLAN = "vlan"
	TypeONT  = "ont"
)

// Limits of a request: opaque ids are bounded so a hostile client cannot fill the tables.
const (
	maxExternalIDLen = 128
	maxItemIDLen     = 64
	maxSpecIDLen     = 64
	maxItems         = 20
	maxReasonLen     = 256
)

// Specification is a TMF634 resource specification: a kind of resource the pool holds.
type Specification struct {
	ID          string
	Name        string
	Type        string
	Description string
}

// Pool is the stock of one specification (TMF685). Total counts the resources in service (not
// retired), Allocated those of them held by an order item, Retired the resources taken out of
// service: a retired resource is in neither Total nor Allocated, even while an order still holds it
// (it is never handed out again once released).
type Pool struct {
	SpecificationID string
	Name            string
	Type            string
	Total           int
	Allocated       int
	Retired         int
}

// Available is the number of resources still free.
func (p Pool) Available() int { return p.Total - p.Allocated }

// LowCapacityPercent is the capacity alert threshold: a pool is low when its free resources are at
// most this share of the resources in service (an empty pool is low too).
const LowCapacityPercent = 20

// Low reports whether the pool is at or below LowCapacityPercent free. The service logs a warning
// ("resource pool low") when an allocation or a retirement leaves a pool low, and the pool API
// shows it as capacity.low.
func (p Pool) Low() bool { return p.Available()*100 <= p.Total*LowCapacityPercent }

// PoolResource is one allocatable resource of a pool (a port, a VLAN id, an ONT) as the pool
// administration sees it. Retired resources stay listed: order items name them as history.
type PoolResource struct {
	ID              string
	SpecificationID string
	Value           string
	// Allocated is whether an order item holds it (a retired resource can still be held).
	Allocated bool
	RetiredAt *time.Time
}

// Retired reports whether the resource is out of service.
func (r PoolResource) Retired() bool { return r.RetiredAt != nil }

// States a pool resource listing can filter on: free (in service and not held), allocated (held,
// retired or not) and retired.
const (
	ResourceFree      = "free"
	ResourceAllocated = "allocated"
	ResourceRetired   = "retired"
)

// maxResourceValueLen bounds a pool resource's value (a port name, a VLAN id, an ONT serial).
const maxResourceValueLen = 128

// ValidateResourceValue returns the value to add to a pool: trimmed, 1-128 characters, no control
// characters.
func ValidateResourceValue(v string) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" || utf8.RuneCountInString(v) > maxResourceValueLen {
		return "", invalid("a pool resource needs a name of 1 to %d characters", maxResourceValueLen)
	}
	if strings.IndexFunc(v, unicode.IsControl) >= 0 {
		return "", invalid("a pool resource name has no control characters")
	}
	return v, nil
}

// PoolResourceFilter selects the resources of a pool listing; an empty State selects all of them.
type PoolResourceFilter struct {
	State  string
	Offset int
	Limit  int
}

// Validate refuses a state that is not one of the listing's.
func (f PoolResourceFilter) Validate() error {
	switch f.State {
	case "", ResourceFree, ResourceAllocated, ResourceRetired:
		return nil
	}
	return invalid("state must be %s, %s or %s", ResourceFree, ResourceAllocated, ResourceRetired)
}

// Allocation is the pool resource an order item holds.
type Allocation struct {
	// ID is the pool resource's own id, Value its name (a port name, a VLAN id, an ONT serial).
	ID    string
	Value string
}

// ReserveRequest asks the network inventory to hold one resource of a specification for an order
// item. Key identifies the reservation: asking twice with the same key is one reservation, and
// Release names the reservation by it. The key is the order item's UID, which NewOrder derives
// from the order's external id and the item's id, so a redelivered command asks for the same
// reservations as the attempt it repeats.
type ReserveRequest struct {
	Key             string
	SpecificationID string
	// Reference is the requester's external id of the order (an RFS or service order item), for
	// the inventory's own audit trail and for reconciling its reservations with the orders. It may
	// be empty.
	Reference string
}

// Limits of a reservation request.
const maxReserveKeyLen = 128

// Validate refuses a request the inventory could not serve.
func (r ReserveRequest) Validate() error {
	switch {
	case r.Key == "" || utf8.RuneCountInString(r.Key) > maxReserveKeyLen:
		return invalid("a reservation needs a key of 1 to %d characters", maxReserveKeyLen)
	case r.SpecificationID == "" || utf8.RuneCountInString(r.SpecificationID) > maxSpecIDLen:
		return invalid("a reservation needs a resource specification id of at most %d characters", maxSpecIDLen)
	case utf8.RuneCountInString(r.Reference) > maxExternalIDLen:
		return invalid("a reservation reference is at most %d characters", maxExternalIDLen)
	}
	return nil
}

// OrderItem is one resource an order asks for.
type OrderItem struct {
	// UID is the service's own id of the row; ID is the requester's id of the item in its order.
	UID             string
	ID              string
	Action          string
	SpecificationID string
	State           string
	Reason          string
	// Resource is the allocated resource: set for a completed item and kept, as history, once the
	// item is cancelled.
	Resource *Allocation
	// CancelledAt and CancellationReason say when and why a completed item gave its resource back
	// (the delete action, or the cancellation of the order).
	CancelledAt        *time.Time
	CancellationReason string
}

// Order is a TMF652 resource order. ExternalID is the requester's id of it (an RFS or a service
// order item): one order per external id, so a repeated command allocates nothing new.
type Order struct {
	ID                 string
	ExternalID         string
	State              string
	Reason             string
	CancellationReason string
	Items              []OrderItem
	CreatedAt          time.Time
	UpdatedAt          time.Time
	CompletedAt        *time.Time
	CancelledAt        *time.Time
}

// ItemRequest is one requested resource.
type ItemRequest struct {
	ID              string
	Action          string
	SpecificationID string
}

// OrderRequest is the command that creates a resource order.
type OrderRequest struct {
	ExternalID string
	Items      []ItemRequest
}

// Validate refuses a request that can never be processed. An item without id gets its position
// (1-based) as id, one without action means add; both are filled by NewOrder, not here.
func (r OrderRequest) Validate() error {
	if r.ExternalID == "" || utf8.RuneCountInString(r.ExternalID) > maxExternalIDLen {
		return invalid("externalId is required, at most %d characters", maxExternalIDLen)
	}
	if len(r.Items) == 0 || len(r.Items) > maxItems {
		return invalid("an order needs 1 to %d order items", maxItems)
	}
	seen := map[string]bool{}
	for i, it := range r.Items {
		id := itemID(it, i)
		switch {
		case utf8.RuneCountInString(id) > maxItemIDLen:
			return invalid("an order item id is at most %d characters", maxItemIDLen)
		case seen[id]:
			return invalid("order item id %q is used twice", id)
		case it.Action != "" && it.Action != ActionAdd:
			return invalid("order item %q: action %q is not supported (only %q)", id, it.Action, ActionAdd)
		case it.SpecificationID == "" || utf8.RuneCountInString(it.SpecificationID) > maxSpecIDLen:
			return invalid("order item %q needs a resourceSpecification id of at most %d characters", id, maxSpecIDLen)
		}
		seen[id] = true
	}
	return nil
}

func itemID(it ItemRequest, position int) string {
	if it.ID != "" {
		return it.ID
	}
	return fmt.Sprint(position + 1)
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidRequest, fmt.Sprintf(format, args...))
}

// NewOrder builds the order of a validated request, every item completed and unallocated: the use
// case allocates them in the transaction that stores the order, and Fail turns it into a failed
// order when one cannot be.
func NewOrder(r OrderRequest, now time.Time) Order {
	o := Order{
		ID: uuid.NewString(), ExternalID: r.ExternalID, State: StateCompleted,
		CreatedAt: now.UTC(), UpdatedAt: now.UTC(), CompletedAt: ptr(now.UTC()),
	}
	for i, it := range r.Items {
		id := itemID(it, i)
		o.Items = append(o.Items, OrderItem{
			UID: ItemUID(r.ExternalID, id), ID: id, Action: ActionAdd,
			SpecificationID: it.SpecificationID, State: StateCompleted,
		})
	}
	return o
}

// itemNamespace is the UUID namespace of ItemUID.
var itemNamespace = uuid.MustParse("5b1c6a52-8f0e-4c1d-9a55-0e7d2f3b6c10")

// ItemUID is the service's id of an order item, a name-based UUID of the order's external id and
// the item's id. It is the key of the item's reservation in the network inventory, so it must not
// change from one attempt to the next: a command redelivered after a lost answer or a failed
// commit reserves the same keys again, and the inventory (which answers a repeated key with the
// first reservation) holds nothing twice.
func ItemUID(externalID, itemID string) string {
	return uuid.NewSHA1(itemNamespace, []byte(externalID+"\x00"+itemID)).String()
}

// Fail turns the order into a failed one: the item at index could not be allocated (reason), so
// the order holds nothing and every item is failed.
func (o *Order) Fail(index int, reason string, now time.Time) {
	o.State, o.Reason, o.UpdatedAt, o.CompletedAt = StateFailed, reason, now.UTC(), nil
	for i := range o.Items {
		o.Items[i].State, o.Items[i].Resource = StateFailed, nil
	}
	o.Items[index].Reason = reason
}

// Release gives back the resources of the completed items whose id is in itemIDs (all the
// completed items when itemIDs is empty): each becomes cancelled, keeping its allocation as
// history. An item that is not completed (failed, or released already) holds nothing and is left
// as it is, so releasing is idempotent. The order stays completed while an item still holds a
// resource and becomes cancelled when none does. It returns the items released by this call, a
// copy as they now are, nil when there were none (the order is then unchanged).
func (o *Order) Release(itemIDs []string, reason string, now time.Time) []OrderItem {
	named := make(map[string]bool, len(itemIDs))
	for _, id := range itemIDs {
		named[id] = true
	}
	at := now.UTC()
	var released []OrderItem
	live := 0
	for i := range o.Items {
		it := &o.Items[i]
		if it.State == StateCompleted && (len(named) == 0 || named[it.ID]) {
			it.State, it.CancelledAt, it.CancellationReason = StateCancelled, ptr(at), reason
			released = append(released, *it)
		}
		if it.State == StateCompleted {
			live++
		}
	}
	if len(released) == 0 {
		return nil
	}
	o.UpdatedAt = at
	if live == 0 {
		o.State, o.CancellationReason, o.CancelledAt = StateCancelled, reason, ptr(at)
	}
	return released
}

// Cancel gives every resource the order still holds back (Release of all the completed items).
func (o *Order) Cancel(reason string, now time.Time) []OrderItem { return o.Release(nil, reason, now) }

// HasItem reports whether the order has an item with the requester's item id.
func (o Order) HasItem(id string) bool {
	for _, it := range o.Items {
		if it.ID == id {
			return true
		}
	}
	return false
}

// OrderRef names an order by its id, or by the requester's external id.
type OrderRef struct {
	ID         string
	ExternalID string
}

// ItemRelease names one order item to give back: the TMF652 delete action on an item. Action is
// delete or empty (which means delete).
type ItemRelease struct {
	ID     string
	Action string
}

// CancelRequest is the command that cancels a resource order and releases its resources: all of
// them, or only those of the order items it names (the delete action, a partial cancellation).
type CancelRequest struct {
	Order  OrderRef
	Items  []ItemRelease
	Reason string
}

// ItemIDs returns the ids of the items the request names, nil for a cancellation of the whole order.
func (r CancelRequest) ItemIDs() []string {
	var ids []string
	for _, it := range r.Items {
		ids = append(ids, it.ID)
	}
	return ids
}

// Validate refuses a cancellation that names no order or one by a malformed id.
func (r CancelRequest) Validate() error {
	switch {
	case (r.Order.ID == "") == (r.Order.ExternalID == ""):
		return invalid("name the order by exactly one of id and externalId")
	case r.Order.ID != "" && !IsCanonicalUUID(r.Order.ID):
		return invalid("resourceOrder.id must be a canonical UUID")
	case utf8.RuneCountInString(r.Order.ExternalID) > maxExternalIDLen:
		return invalid("externalId is at most %d characters", maxExternalIDLen)
	case utf8.RuneCountInString(r.Reason) > maxReasonLen:
		return invalid("cancellationReason is at most %d characters", maxReasonLen)
	}
	return r.validateItems()
}

func (r CancelRequest) validateItems() error {
	if len(r.Items) > maxItems {
		return invalid("a cancellation names 1 to %d order items, or none for the whole order", maxItems)
	}
	seen := map[string]bool{}
	for _, it := range r.Items {
		switch {
		case it.ID == "":
			return invalid("an order item to delete needs an id")
		case utf8.RuneCountInString(it.ID) > maxItemIDLen:
			return invalid("an order item id is at most %d characters", maxItemIDLen)
		case seen[it.ID]:
			return invalid("order item %q is named twice", it.ID)
		case it.Action != "" && it.Action != ActionDelete:
			return invalid("order item %q: action %q is not supported (only %q)", it.ID, it.Action, ActionDelete)
		}
		seen[it.ID] = true
	}
	return nil
}

// IsCanonicalUUID reports whether s is a UUID in its canonical form: 36 characters, lower-case
// hex with hyphens. uuid.Parse alone also accepts 32-hex, braced, urn:uuid and upper-case forms.
func IsCanonicalUUID(s string) bool {
	u, err := uuid.Parse(s)
	return err == nil && u.String() == s
}

// ExhaustedReason is the reason of an order item whose pool has no free resource.
func ExhaustedReason(specificationID string) string {
	return "no free resource of " + specificationID + " in the pool"
}

// OrderFilter selects the orders of a listing; empty fields select everything.
type OrderFilter struct {
	ExternalID string
	State      string
	Offset     int
	Limit      int
}

func ptr[T any](v T) *T { return &v }

// Checkout capacity hold (gap-025-checkout-capacity-hold). The checkout saga's INVENTORY step
// (cmd.inventory.resource.reserve on ex.domain.order) is answered here by a capacity check, not a
// hold: see docs/ARCHITECTURE.md section 10.
const (
	// ReasonInsufficientCapacity is the stable reason code of evt.inventory.resource.failed.
	ReasonInsufficientCapacity = "InsufficientCapacity"
)

// CheckoutPlan lists the resource specifications whose pools a checkout must find stocked: what
// an access service (RFS_GPON) takes, one of each (docs/ANALYSIS_BROADBAND.md s.5.2). It mirrors
// the resource plan of Service Ordering (services/service-ordering/internal/core/domain/resource.go),
// which asks for the real allocation after checkout. The cart names offerings, not RFS, so the
// check is the same whatever the cart holds.
var CheckoutPlan = []string{"RS_PORT", "RS_VLAN", "RS_ONT"}

// CapacityVerdict is the answer of the checkout capacity check.
type CapacityVerdict struct {
	// Short lists the specifications of CheckoutPlan whose pool has no free resource (or does
	// not exist), in plan order.
	Short []string
}

// Granted reports whether every pool of the plan has a free resource.
func (v CapacityVerdict) Granted() bool { return len(v.Short) == 0 }

// CheckCapacity judges the pools against CheckoutPlan: a specification whose pool has fewer than
// one free resource, or is absent from pools, is short.
func CheckCapacity(pools []Pool) CapacityVerdict {
	free := make(map[string]int, len(pools))
	for _, p := range pools {
		free[p.SpecificationID] = p.Available()
	}
	var v CapacityVerdict
	for _, spec := range CheckoutPlan {
		if free[spec] < 1 {
			v.Short = append(v.Short, spec)
		}
	}
	return v
}

// Capacity query (gap-025-resource-inventory-followups). Qualification asks for the free ports of
// a location (query.inventory.resource.capacity on ex.domain.market: locationId and resourceType)
// and this service answers from its pools. The pools hold no location (a pool is all the
// resources of one specification), so the answer is the capacity of the whole pool whatever the
// location: a deliberate simplification, see docs/ARCHITECTURE.md section 11.

// capacityPools maps the resource types of the query to the specification whose pool answers.
// Both port types of docs/interfaces/inventory.json are the access port, RS_PORT.
var capacityPools = map[string]string{"OLT_PORT": "RS_PORT", "GPON_PORT": "RS_PORT"}

// SpecificationForResourceType returns the specification whose pool answers a capacity query for
// the resource type, and false for a type no pool serves.
func SpecificationForResourceType(resourceType string) (string, bool) {
	id, ok := capacityPools[resourceType]
	return id, ok
}

// Capacity is the answer of the capacity query, the shape of docs/interfaces/inventory.json.
// Reserved is always 0: the checkout check holds nothing, so no resource is reserved apart from
// the allocated ones.
type Capacity struct {
	Total    int `json:"total"`
	Used     int `json:"used"`
	Reserved int `json:"reserved"`
	Free     int `json:"free"`
}

// CapacityOf reads the capacity of a pool: its resources in service (retired ones are not stock),
// those held by an order item, and the rest.
func CapacityOf(p Pool) Capacity {
	return Capacity{Total: p.Total, Used: p.Allocated, Free: p.Available()}
}
