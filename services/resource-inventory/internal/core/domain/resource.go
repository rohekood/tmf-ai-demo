// Package domain holds the Resource Inventory entities and rules, free of any framework.
package domain

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// Resource lifecycle states. An allocated resource is recorded reserved; evt.service.activation.completed
// (the network applied the configuration and the post-activation test passed) moves the resources of
// the activated service in service, passing through installed in the same step (installed stays a
// valid state and filter value, and a source of the transition, but nothing parks a resource there:
// no event says "applied" apart from "tested"); retired is where a cancelled resource order
// leaves its resources (the inventory record of that allocation ends: it says nothing about the
// pool, where Resource Allocation puts the resource back in stock).
const (
	StateReserved  = "reserved"
	StateInstalled = "installed"
	StateInService = "inService"
	StateRetired   = "retired"
)

// ValidState reports whether s is a lifecycle state.
func ValidState(s string) bool {
	switch s {
	case StateReserved, StateInstalled, StateInService, StateRetired:
		return true
	}
	return false
}

// ResourceStatus is the TMF639 resourceStatus (standby, alarm, available, reserved, unknown,
// suspended) a lifecycle state is reported as: reserved is reserved, installed is standby (there,
// not carrying traffic), inService is available, retired is suspended (the closest TMF value for a
// resource that is no longer assigned).
func ResourceStatus(state string) string {
	switch state {
	case StateReserved:
		return "reserved"
	case StateInstalled:
		return "standby"
	case StateInService:
		return "available"
	}
	return "suspended"
}

// UsageState is the TMF639 usageState (idle, active, busy): only a resource in service is active.
func UsageState(state string) string {
	if state == StateInService {
		return "active"
	}
	return "idle"
}

// ActionAdd is the resource order item action that allocates a resource; any other action
// allocates (and so records) none.
const ActionAdd = "add"

// ErrInvalidEvent marks an event that can never be processed, however often it is redelivered:
// the caller dead-letters it instead of retrying.
var ErrInvalidEvent = errors.New("invalid resource order event")

// ErrNotFound is returned when no resource has the requested id.
var ErrNotFound = errors.New("resource not found")

// ResourceOrderEvent is evt.resource.order.completed or .cancelled (docs/interfaces/resource-allocation.json):
// the resource order with the resource each item holds (a cancelled order keeps them as history).
type ResourceOrderEvent struct {
	ResourceOrderID string
	ExternalID      string
	Items           []OrderItem
}

// OrderItem is one item of the resource order and the pool resource it holds.
type OrderItem struct {
	ID              string
	Action          string
	ResourceID      string
	ResourceName    string
	SpecificationID string
}

// ServiceActivationStateCompleted is the state of the activation in evt.service.activation.completed.
const ServiceActivationStateCompleted = "completed"

// ServiceActivationEvent is evt.service.activation.completed (docs/interfaces/service-activation.json):
// the activation of one resource facing item of a service order. Its ExternalID, <service order
// id>:<item id>, is also the externalId of the item's resource order, which Resource Inventory keeps
// on the resources: it names the resources the activation put in service.
type ServiceActivationEvent struct {
	ExternalID string
	State      string
}

// Validate rejects an event that names no activation or is not a completion: nothing could be
// matched to a resource, and redelivering it would not change that.
func (e ServiceActivationEvent) Validate() error {
	if e.ExternalID == "" {
		return fmt.Errorf("%w: serviceActivation has no externalId", ErrInvalidEvent)
	}
	if e.State != ServiceActivationStateCompleted {
		return fmt.Errorf("%w: serviceActivation %s is %q, not completed", ErrInvalidEvent, e.ExternalID, e.State)
	}
	return nil
}

// Validate rejects an event whose resource order id is not a UUID: no resource could be keyed to it.
func (e ResourceOrderEvent) Validate() error {
	if _, err := uuid.Parse(e.ResourceOrderID); err != nil {
		return fmt.Errorf("%w: resourceOrder id %q is not a UUID", ErrInvalidEvent, e.ResourceOrderID)
	}
	return nil
}

// Resource is one TMF639 inventory resource: the port, VLAN id or ONT one item of a resource order holds.
type Resource struct {
	ID string
	// ResourceOrderID and ResourceOrderItemID are unique together, so a redelivered event creates
	// nothing twice.
	ResourceOrderID     string
	ResourceOrderItemID string
	ExternalID          string
	// PoolResourceID is the id of the resource in Resource Allocation's pool.
	PoolResourceID  string
	Name            string
	SpecificationID string
	State           string
	// RetiredAt is set exactly when State is retired.
	RetiredAt *time.Time
	CreatedAt time.Time
}

// Filter narrows a list: an empty field matches everything.
type Filter struct {
	State           string
	SpecificationID string
	Name            string
	ExternalID      string
}

// ResourcesOf builds the resources of a resource order, one per "add" item, in the given state
// (reserved for a completed order, retired for a cancelled one, with its retirement time). An item
// without an id, or an "add" item without the pool resource it holds, cannot be recorded, so the
// event is invalid (ErrInvalidEvent).
func ResourcesOf(e ResourceOrderEvent, state string, now time.Time) ([]Resource, error) {
	resources := make([]Resource, 0, len(e.Items))
	for i, it := range e.Items {
		if it.ID == "" {
			return nil, fmt.Errorf("%w: resource order %s item %d has no id", ErrInvalidEvent, e.ResourceOrderID, i)
		}
		if it.Action != ActionAdd {
			continue
		}
		if it.ResourceID == "" || it.ResourceName == "" {
			return nil, fmt.Errorf("%w: resource order %s item %s holds no resource", ErrInvalidEvent, e.ResourceOrderID, it.ID)
		}
		r := Resource{
			ID: uuid.NewString(), ResourceOrderID: e.ResourceOrderID, ResourceOrderItemID: it.ID,
			ExternalID: e.ExternalID, PoolResourceID: it.ResourceID, Name: it.ResourceName,
			SpecificationID: it.SpecificationID, State: state, CreatedAt: now.UTC(),
		}
		if state == StateRetired {
			at := now.UTC()
			r.RetiredAt = &at
		}
		resources = append(resources, r)
	}
	return resources, nil
}
