// Package domain holds the Service Inventory entities and rules, free of any framework.
package domain

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// Service states (TMF638 ServiceStateType). A service is created active when its service order
// completes and becomes terminated when its product order is cancelled (ProductOrderCancelled) or
// when a completed service order of delete items takes it down (TerminationsOf); the other states
// are valid filter values, and the transitions to them (inactive and the rest with activation) are
// follow-ups.
const (
	StateFeasibilityChecked = "feasibilityChecked"
	StateDesigned           = "designed"
	StateReserved           = "reserved"
	StateInactive           = "inactive"
	StateActive             = "active"
	StateTerminated         = "terminated"
)

// ValidState reports whether s is a TMF638 service state.
func ValidState(s string) bool {
	switch s {
	case StateFeasibilityChecked, StateDesigned, StateReserved, StateInactive, StateActive, StateTerminated:
		return true
	}
	return false
}

// ServiceOrderStateCompleted is the state of a service order whose services exist (TMF641).
const ServiceOrderStateCompleted = "completed"

// ActionAdd is the service order item action that creates a service; any other action creates none.
const ActionAdd = "add"

// ErrInvalidEvent marks an event that can never be processed, however often it is redelivered:
// the caller dead-letters it instead of retrying.
var ErrInvalidEvent = errors.New("invalid service order event")

// ErrNotFound is returned when no service has the requested id.
var ErrNotFound = errors.New("service not found")

// Results of evt.order.management.cancelled (docs/interfaces/order-management.json). Only the first two
// mean a cancelled product order; not_found names no order.
const (
	ProductCancelResultCancelled        = "cancelled"
	ProductCancelResultAlreadyCancelled = "already_cancelled"
)

// ProductOrderCancelledEvent is evt.order.management.cancelled: the product order the services of
// which are terminated when Result says it is cancelled.
type ProductOrderCancelledEvent struct {
	OrderID string
	Result  string
}

// Cancelled reports whether the event says the product order is cancelled (a redelivered cancel
// included): the only results that terminate services.
func (e ProductOrderCancelledEvent) Cancelled() bool {
	return e.Result == ProductCancelResultCancelled || e.Result == ProductCancelResultAlreadyCancelled
}

// Validate rejects a cancelled event that names no order: no service could be matched to it.
func (e ProductOrderCancelledEvent) Validate() error {
	if e.OrderID == "" {
		return fmt.Errorf("%w: product order cancel without an orderId", ErrInvalidEvent)
	}
	return nil
}

// ServiceOrderEvent is evt.service.order.state.changed (docs/interfaces/service-ordering.json):
// the service order Service Ordering moved into State, with its customer and items.
type ServiceOrderEvent struct {
	ServiceOrderID string
	// ProductOrderID is the product order the service order fulfils (the event's orderId).
	ProductOrderID string
	SagaID         string
	CustomerID     string
	State          string
	Items          []ServiceOrderItem
}

// ActionDelete is the service order item action that takes a service down: it names the item of the
// service order that created the service (Terminates).
const ActionDelete = "delete"

// Target names the service a delete item terminates: the item of the service order of the product
// order that created it. (ProductOrderID, ServiceOrderItemID) is how the service is found.
type Target struct {
	ProductOrderID     string
	ServiceOrderItemID string
}

// ServiceOrderItem is one item of the service order.
type ServiceOrderItem struct {
	ID              string
	Action          string
	SpecificationID string
	// Terminates is set on a delete item.
	Terminates *Target
}

// Completed reports whether the event announces a completed service order, the only state that
// creates services.
func (e ServiceOrderEvent) Completed() bool { return e.State == ServiceOrderStateCompleted }

// Validate rejects an event whose service order id is not a UUID: no service could be keyed to it.
func (e ServiceOrderEvent) Validate() error {
	if _, err := uuid.Parse(e.ServiceOrderID); err != nil {
		return fmt.Errorf("%w: serviceOrder id %q is not a UUID", ErrInvalidEvent, e.ServiceOrderID)
	}
	return nil
}

// Service is one TMF638 service instance owned by a customer: one per item of a completed service order.
type Service struct {
	ID string
	// ServiceOrderID and ServiceOrderItemID are unique together, so a redelivered event creates
	// nothing twice.
	ServiceOrderID     string
	ServiceOrderItemID string
	ProductOrderID     string
	SagaID             string
	CustomerID         string
	SpecificationID    string
	State              string
	CreatedAt          time.Time
}

// Filter narrows a list: an empty field matches everything.
type Filter struct {
	CustomerID string
	State      string
}

// ServicesOf builds the services of a completed service order, one per "add" item, active. An
// item without an id cannot be keyed, so the event is invalid (ErrInvalidEvent).
func ServicesOf(e ServiceOrderEvent, now time.Time) ([]Service, error) {
	services := make([]Service, 0, len(e.Items))
	for i, it := range e.Items {
		if it.ID == "" {
			return nil, fmt.Errorf("%w: service order %s item %d has no id", ErrInvalidEvent, e.ServiceOrderID, i)
		}
		if it.Action != ActionAdd {
			continue
		}
		services = append(services, Service{
			ID: uuid.NewString(), ServiceOrderID: e.ServiceOrderID, ServiceOrderItemID: it.ID,
			ProductOrderID: e.ProductOrderID, SagaID: e.SagaID, CustomerID: e.CustomerID,
			SpecificationID: it.SpecificationID, State: StateActive, CreatedAt: now.UTC(),
		})
	}
	return services, nil
}

// TerminationsOf returns the services a completed service order of delete items takes down, one per
// delete item. A delete item that names no service (or an item without an id) cannot be matched, so
// the event is invalid (ErrInvalidEvent).
func TerminationsOf(e ServiceOrderEvent) ([]Target, error) {
	var targets []Target
	for i, it := range e.Items {
		if it.Action != ActionDelete {
			continue
		}
		if it.Terminates == nil || it.Terminates.ProductOrderID == "" || it.Terminates.ServiceOrderItemID == "" {
			return nil, fmt.Errorf("%w: service order %s delete item %d names no service item it terminates", ErrInvalidEvent, e.ServiceOrderID, i)
		}
		targets = append(targets, *it.Terminates)
	}
	return targets, nil
}

// ErasureResult is what erasing one customer changed: the services whose owner was replaced by a
// tombstone id and the audit rows redacted. Both are zero for a customer the service never knew
// (or one it already erased).
type ErasureResult struct {
	Services  int64
	AuditRows int64
}
