package domain

import (
	"strings"
	"time"
)

// EvtOrderManagementInstallationCompleted is the event this service consumes from
// q.service.ordering.installation (bound to ex.domain.order): the installation visit of the product
// order was completed (docs/interfaces/order-management.json).
const EvtOrderManagementInstallationCompleted = "evt.order.management.installation.completed"

// InstallationRequiredCharacteristic is the service characteristic that says the service needs a
// technician's visit before it can be handed over (TMF641 serviceCharacteristic of the service order
// item, declared by the service specification in the catalog, TMF633 serviceSpecCharacteristic):
// with the value "true" the service order does not complete on its activation results alone, it
// waits for the recorded installation of its product order.
const InstallationRequiredCharacteristic = "InstallationRequired"

// InstallationRequired reports whether the order needs a recorded installation to complete: an add
// order with an item that carries InstallationRequired=true. A termination never does.
func (o Order) InstallationRequired() bool {
	if o.IsTermination() {
		return false
	}
	for _, it := range o.Items {
		for _, c := range it.Characteristics {
			if c.Name == InstallationRequiredCharacteristic && strings.EqualFold(strings.TrimSpace(c.Value), "true") {
				return true
			}
		}
	}
	return false
}

// Installation is the record that the installation visit of a product order was completed.
type Installation struct {
	// OrderID is the product order (Order.ProductOrderID of the service orders it is awaited by).
	OrderID     string
	WorkOrderID string
	// CompletedAt is when the work order was completed, RecordedAt when this service noted it.
	CompletedAt time.Time
	RecordedAt  time.Time
}

// InstallationCommand is evt.order.management.installation.completed as this service reads it.
type InstallationCommand struct {
	OrderID     string
	WorkOrderID string
	CompletedAt time.Time
}

// Validate refuses an event that names no product order or no work order.
func (c InstallationCommand) Validate() error {
	if c.OrderID == "" || tooLong(c.OrderID, maxExternalIDLen) {
		return invalid("orderId is required, at most %d characters", maxExternalIDLen)
	}
	if c.WorkOrderID == "" || tooLong(c.WorkOrderID, maxIDLen) {
		return invalid("workOrderId is required, at most %d characters", maxIDLen)
	}
	return nil
}

// NewInstallation returns the record of the command.
func NewInstallation(c InstallationCommand, now time.Time) Installation {
	return Installation{OrderID: c.OrderID, WorkOrderID: c.WorkOrderID, CompletedAt: stamp(c.CompletedAt), RecordedAt: stamp(now)}
}
