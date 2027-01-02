// Package domain is the model of Service Ordering Management: the TMF641 service order that the
// order decomposition commands, and its state machine. It has no dependency on the database, the
// broker or HTTP.
package domain

import (
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Errors the adapters map: ErrNotFound is a 404, ErrInvalidRequest a 400 (an invalid command is
// dead-lettered), ErrInvalidTransition a 409.
var (
	ErrNotFound          = errors.New("not found")
	ErrInvalidRequest    = errors.New("invalid request")
	ErrInvalidTransition = errors.New("invalid state transition")
)

// Routing keys. The command is consumed from q.service.ordering (bound to ex.domain.service in
// scripts/rabbitmq/definitions.json); the event is published to the same exchange.
const (
	CmdServiceOrderCreate       = "cmd.service.order.create"
	EvtServiceOrderStateChanged = "evt.service.order.state.changed"

	// CmdResourceOrderCreate and CmdResourceOrderCancel are the commands this service sends to
	// Resource Allocation (ex.domain.resource -> q.resource.allocation); EvtResourceOrderCompleted
	// and EvtResourceOrderFailed are the answers it consumes (q.service.ordering.resource).
	CmdResourceOrderCreate    = "cmd.resource.order.create"
	CmdResourceOrderCancel    = "cmd.resource.order.cancel"
	EvtResourceOrderCompleted = "evt.resource.order.completed"
	EvtResourceOrderFailed    = "evt.resource.order.failed"

	// EvtOrderManagementCancelled is the event this service consumes from q.service.ordering.cancel
	// (bound to ex.domain.order): the product order was cancelled, so is its service order.
	EvtOrderManagementCancelled = "evt.order.management.cancelled"
)

// Results of evt.order.management.cancelled (Order Management). Only the first two mean that the
// product order is cancelled; not_found says there was no such order.
const (
	ProductCancelResultCancelled        = "cancelled"
	ProductCancelResultAlreadyCancelled = "already_cancelled"
)

// CancellationReasonProductOrder is the cancellation reason of a service order cancelled because
// its product order was.
const CancellationReasonProductOrder = "the product order was cancelled"

// Service order item actions: add brings a service into being, delete takes down the service an
// earlier add created (a terminated product). An order is all adds or all deletes.
const (
	ActionAdd    = "add"
	ActionDelete = "delete"
)

const (
	typeCustomerFacingSpec = "CustomerFacingServiceSpecification"
	typeResourceFacingSpec = "ResourceFacingServiceSpecification"
	relationshipReliesOn   = "reliesOn"
)

// Limits of a request: opaque ids and free text are bounded so a hostile client cannot fill the tables.
const (
	maxExternalIDLen        = 128
	maxIDLen                = 128
	maxItems                = 50
	maxCharacteristics      = 50
	maxCharacteristicLen    = 256
	maxRelationshipsPerItem = 50
	maxReasonLen            = 256
	maxFreeTextLen          = 128
)

// Service order and order item states (TMF641 ServiceOrderStateType, the subset of the first
// slice). An order is acknowledged when stored, inProgress once fulfilment started, and ends
// completed, failed or cancelled. The items follow the order: the first slice has no fulfilment
// component that reports per item (activation and resource orders plug in later).
const (
	StateAcknowledged = "acknowledged"
	StateInProgress   = "inProgress"
	StateCompleted    = "completed"
	StateFailed       = "failed"
	StateCancelled    = "cancelled"
)

// transitions is the state machine: from -> the states it may move to. completed, failed and
// cancelled are final. An order in progress can be cancelled or failed: the use case then gives
// back the resources its resource orders hold (cmd.resource.order.cancel, resource.go); undoing
// other started work (deactivating a service) belongs to the activation task.
var transitions = map[string][]string{
	StateAcknowledged: {StateInProgress, StateFailed, StateCancelled},
	StateInProgress:   {StateCompleted, StateFailed, StateCancelled},
}

// CanTransition reports whether the state machine allows from -> to.
func CanTransition(from, to string) bool {
	for _, s := range transitions[from] {
		if s == to {
			return true
		}
	}
	return false
}

// Characteristic is a TMF641 service characteristic the order sets (name and value).
type Characteristic struct {
	Name  string
	Value string
}

// Relationship is a TMF641 OrderItemRelationship to another item of the same order.
type Relationship struct {
	Type   string
	ItemID string
}

// Target names the service item a delete item takes down: the item of the service order whose
// external id is OrderID (the product order that sold the service).
type Target struct {
	OrderID string
	ItemID  string
}

// OrderItem is one TMF641 service order item.
type OrderItem struct {
	ID     string
	Action string
	// Terminates is set on a delete item.
	Terminates         *Target
	ProductOrderItemID string
	OfferingID         string
	SpecificationID    string
	// SpecificationType is the @referredType of the specification: customer or resource facing.
	SpecificationType string
	Characteristics   []Characteristic
	Relationships     []Relationship
	State             string
}

// Order is a TMF641 service order. ExternalID is the requester's id of it (the product order id):
// one order per external id, so a repeated command stores and announces nothing new.
type Order struct {
	ID         string
	ExternalID string
	// OrderID, SagaID and CustomerID are the product order, its checkout saga and its customer
	// (opaque ids, may be empty) the order came from.
	OrderID            string
	SagaID             string
	CustomerID         string
	State              string
	Reason             string
	CancellationReason string
	Items              []OrderItem
	CreatedAt          time.Time
	UpdatedAt          time.Time
	StartedAt          *time.Time
	CompletedAt        *time.Time
	CancelledAt        *time.Time
	// AwaitingInstallationSince is set when the order is inProgress with every activation completed
	// and waits for the recorded installation of its product order (InstallationRequired).
	AwaitingInstallationSince *time.Time
	// NothingToFulfil is set, for the announcement of a newly stored order only (it is not stored),
	// when fulfilment is on and no item of the order needs a pool resource: nothing starts it, so it
	// stays acknowledged until a component takes it. The event carries it so Order Management does
	// not make the product wait for a final state that will not come.
	NothingToFulfil bool
}

// ItemRequest is one requested service order item.
type ItemRequest struct {
	ID                 string
	Action             string
	Terminates         *Target
	ProductOrderItemID string
	OfferingID         string
	SpecificationID    string
	SpecificationType  string
	Characteristics    []Characteristic
	Relationships      []Relationship
}

// OrderRequest is the command that creates a service order.
type OrderRequest struct {
	ExternalID string
	OrderID    string
	SagaID     string
	CustomerID string
	Items      []ItemRequest
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidRequest, fmt.Sprintf(format, args...))
}

func tooLong(s string, n int) bool { return utf8.RuneCountInString(s) > n }

// Validate refuses a request that can never be processed.
func (r OrderRequest) Validate() error {
	if r.ExternalID == "" || tooLong(r.ExternalID, maxExternalIDLen) {
		return invalid("externalId is required, at most %d characters", maxExternalIDLen)
	}
	for name, v := range map[string]string{"orderId": r.OrderID, "sagaId": r.SagaID, "customerId": r.CustomerID} {
		if tooLong(v, maxFreeTextLen) {
			return invalid("%s is at most %d characters", name, maxFreeTextLen)
		}
	}
	if len(r.Items) == 0 || len(r.Items) > maxItems {
		return invalid("a service order needs 1 to %d service order items", maxItems)
	}
	ids := map[string]bool{}
	deletes := 0
	for _, it := range r.Items {
		ids[it.ID] = true
		if it.Action == ActionDelete {
			deletes++
		}
	}
	if deletes != 0 && deletes != len(r.Items) {
		return invalid("a service order is either all add items or all delete items")
	}
	seen := map[string]bool{}
	for _, it := range r.Items {
		if err := it.validate(seen, ids); err != nil {
			return err
		}
		seen[it.ID] = true
	}
	return nil
}

func (it ItemRequest) validate(seen, ids map[string]bool) error {
	switch {
	case it.ID == "" || tooLong(it.ID, maxIDLen):
		return invalid("a service order item needs an id of at most %d characters", maxIDLen)
	case seen[it.ID]:
		return invalid("service order item id %q is used twice", it.ID)
	case it.Action != "" && it.Action != ActionAdd && it.Action != ActionDelete:
		return invalid("service order item %q: action %q is not supported (add or delete)", it.ID, it.Action)
	case it.Action == ActionDelete && (it.Terminates == nil || it.Terminates.OrderID == "" || it.Terminates.ItemID == "" ||
		tooLong(it.Terminates.OrderID, maxExternalIDLen) || tooLong(it.Terminates.ItemID, maxIDLen)):
		return invalid("service order item %q: a delete item names the item it terminates (terminates.orderId, terminates.itemId)", it.ID)
	case it.Action != ActionDelete && it.Terminates != nil:
		return invalid("service order item %q: only a delete item terminates another", it.ID)
	case it.SpecificationID == "" || tooLong(it.SpecificationID, maxIDLen):
		return invalid("service order item %q needs a serviceSpecification id of at most %d characters", it.ID, maxIDLen)
	case it.SpecificationType != "" && it.SpecificationType != typeCustomerFacingSpec && it.SpecificationType != typeResourceFacingSpec:
		return invalid("service order item %q: serviceSpecification @referredType %q is not a service specification type", it.ID, it.SpecificationType)
	case tooLong(it.ProductOrderItemID, maxIDLen) || tooLong(it.OfferingID, maxIDLen):
		return invalid("service order item %q: productOrderItemId and offeringId are at most %d characters", it.ID, maxIDLen)
	case len(it.Characteristics) > maxCharacteristics:
		return invalid("service order item %q has more than %d characteristics", it.ID, maxCharacteristics)
	case len(it.Relationships) > maxRelationshipsPerItem:
		return invalid("service order item %q has more than %d relationships", it.ID, maxRelationshipsPerItem)
	}
	for _, c := range it.Characteristics {
		if c.Name == "" || tooLong(c.Name, maxCharacteristicLen) || tooLong(c.Value, maxCharacteristicLen) {
			return invalid("service order item %q: a characteristic needs a name; name and value are at most %d characters", it.ID, maxCharacteristicLen)
		}
	}
	for _, rel := range it.Relationships {
		if rel.Type != relationshipReliesOn {
			return invalid("service order item %q: relationshipType %q is not supported (only %q)", it.ID, rel.Type, relationshipReliesOn)
		}
		if !ids[rel.ItemID] || rel.ItemID == it.ID {
			return invalid("service order item %q relies on %q, which is not another item of the order", it.ID, rel.ItemID)
		}
	}
	return nil
}

// stamp is a time as the database keeps it (UTC, microseconds), so the order a request answers
// with and the events it records read the same as the order read back later.
func stamp(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }

// NewOrder builds the acknowledged order of a validated request.
func NewOrder(r OrderRequest, now time.Time) Order {
	o := Order{
		ID: uuid.NewString(), ExternalID: r.ExternalID, OrderID: r.OrderID, SagaID: r.SagaID, CustomerID: r.CustomerID,
		State: StateAcknowledged, CreatedAt: stamp(now), UpdatedAt: stamp(now),
	}
	for _, it := range r.Items {
		action := ActionAdd
		if it.Action == ActionDelete {
			action = ActionDelete
		}
		o.Items = append(o.Items, OrderItem{
			ID: it.ID, Action: action, Terminates: it.Terminates, ProductOrderItemID: it.ProductOrderItemID, OfferingID: it.OfferingID,
			SpecificationID: it.SpecificationID, SpecificationType: it.SpecificationType,
			Characteristics: it.Characteristics, Relationships: it.Relationships, State: StateAcknowledged,
		})
	}
	return o
}

// IsTermination reports whether the order takes services down: its items are deletes.
func (o Order) IsTermination() bool {
	return len(o.Items) > 0 && o.Items[0].Action == ActionDelete
}

// Transition moves the order, and with it every item, to the state to. It returns false and
// changes nothing when the order is in that state already (so a repeated request is idempotent)
// and ErrInvalidTransition when the state machine does not allow it. reason is the failure reason
// of a failed order and the cancellation reason of a cancelled one.
func (o *Order) Transition(to, reason string, now time.Time) (changed bool, err error) {
	if o.State == to {
		return false, nil
	}
	if !CanTransition(o.State, to) {
		return false, fmt.Errorf("%w: %s to %s", ErrInvalidTransition, o.State, to)
	}
	t := stamp(now)
	o.State, o.UpdatedAt = to, t
	switch to {
	case StateInProgress:
		o.StartedAt = &t
	case StateCompleted:
		o.CompletedAt = &t
	case StateFailed:
		o.Reason = reason
	case StateCancelled:
		o.CancellationReason, o.CancelledAt = reason, &t
	}
	for i := range o.Items {
		o.Items[i].State = to
	}
	return true, nil
}

// OrderRef names an order by its id, or by the requester's external id.
type OrderRef struct {
	ID         string
	ExternalID string
}

// Validate refuses a reference that names no order, both, or one by a malformed id.
func (r OrderRef) Validate() error {
	switch {
	case (r.ID == "") == (r.ExternalID == ""):
		return invalid("name the service order by exactly one of id and externalId")
	case r.ID != "" && !IsCanonicalUUID(r.ID):
		return invalid("serviceOrder.id must be a canonical UUID")
	case tooLong(r.ExternalID, maxExternalIDLen):
		return invalid("externalId is at most %d characters", maxExternalIDLen)
	}
	return nil
}

// TransitionRequest asks for a state change of an order.
type TransitionRequest struct {
	Order  OrderRef
	To     string
	Reason string
}

// Validate refuses a request for a state that is not a target of the state machine, a failure
// without a reason, or a reason that is too long.
func (r TransitionRequest) Validate() error {
	if err := r.Order.Validate(); err != nil {
		return err
	}
	switch {
	case r.To == StateAcknowledged || !isState(r.To):
		return invalid("state %q is not one an order can be moved to (inProgress, completed, failed or cancelled)", r.To)
	case r.To == StateFailed && r.Reason == "":
		return invalid("a failed service order needs a reason")
	case tooLong(r.Reason, maxReasonLen):
		return invalid("the reason is at most %d characters", maxReasonLen)
	}
	return nil
}

func isState(s string) bool {
	switch s {
	case StateAcknowledged, StateInProgress, StateCompleted, StateFailed, StateCancelled:
		return true
	}
	return false
}

// IsCanonicalUUID reports whether s is a UUID in its canonical form: 36 characters, lower-case
// hex with hyphens. uuid.Parse alone also accepts 32-hex, braced, urn:uuid and upper-case forms.
func IsCanonicalUUID(s string) bool {
	u, err := uuid.Parse(s)
	return err == nil && u.String() == s
}

// OrderFilter selects the orders of a listing; empty fields select everything.
type OrderFilter struct {
	ExternalID string
	OrderID    string
	State      string
	Offset     int
	Limit      int
}
