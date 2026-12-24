// Package domain holds the Order Management entities and rules, free of any framework.
package domain

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// ProductOrder states (TMF622 ProductOrder.state): the order is acknowledged when the saga
// stores it and cancelled by cmd.order.management.cancel (a terminal state).
const (
	StateAcknowledged = "acknowledged"
	StateCancelled    = "cancelled"
	// StateCompleted is set when the checkout saga reports COMPLETED for the order (payment
	// authorised, inventory reserved, order stored): the order is then fulfilled as far as this
	// scope goes and evt.order.management.completed is published (a terminal state).
	StateCompleted = "completed"
)

// Results of completing an order (the outcome of the saga's COMPLETED status for one order).
const (
	// CompleteResultCompleted: the order was acknowledged and is now completed (the event was queued).
	CompleteResultCompleted = "completed"
	// CompleteResultAlreadyCompleted: a redelivery, nothing changed and nothing was queued.
	CompleteResultAlreadyCompleted = "already_completed"
	// CompleteResultCancelled: the order was cancelled, which is terminal; it is never completed.
	CompleteResultCancelled = "cancelled"
)

// Results of cmd.order.management.cancel, as answered in evt.order.management.cancelled
// (docs/interfaces/order-management.json).
const (
	CancelResultCancelled        = "cancelled"
	CancelResultAlreadyCancelled = "already_cancelled"
	CancelResultNotFound         = "not_found"
)

// ErrInvalidCommand marks a command that can never be processed, however often it is
// redelivered: the caller dead-letters it instead of retrying.
var ErrInvalidCommand = errors.New("invalid order command")

// ErrNotFound is returned when no order has the requested id.
var ErrNotFound = errors.New("order not found")

// CreateCommand is cmd.order.management.create: the cart payload the saga carries plus its sagaId.
type CreateCommand struct {
	SagaID     string
	CartID     string
	CustomerID string
	// Cart is the cart payload exactly as received (JSON), kept with the order.
	Cart []byte
}

// Validate rejects a command whose sagaId is not a UUID: POCV drops a reply it cannot match to
// a saga, so an order created for such a command could never complete anything.
func (c CreateCommand) Validate() error {
	if _, err := uuid.Parse(c.SagaID); err != nil {
		return fmt.Errorf("%w: sagaId %q is not a UUID", ErrInvalidCommand, c.SagaID)
	}
	return nil
}

// CancelCommand is cmd.order.management.cancel: the compensation POCV queues for an order created
// after its saga timed out.
type CancelCommand struct {
	SagaID  string
	OrderID string
	Reason  string
}

// Validate rejects a command whose sagaId is not a UUID: such a command can never be processed,
// however often it is redelivered, and its answer could not be matched to a saga. An orderId
// that is not a UUID is not invalid: no order can have it, so the command is answered not_found.
func (c CancelCommand) Validate() error {
	if _, err := uuid.Parse(c.SagaID); err != nil {
		return fmt.Errorf("%w: sagaId %q is not a UUID", ErrInvalidCommand, c.SagaID)
	}
	return nil
}

// CompleteCommand is the saga's COMPLETED status for an order (evt.order.saga.status.changed).
type CompleteCommand struct {
	OrderID string
}

// Validate rejects a command whose orderId is not a UUID: no order can have it, however often the
// event is redelivered.
func (c CompleteCommand) Validate() error {
	if _, err := uuid.Parse(c.OrderID); err != nil {
		return fmt.Errorf("%w: orderId %q is not a UUID", ErrInvalidCommand, c.OrderID)
	}
	return nil
}

// ProductOrder is the order stored for a saga. SagaID is unique: a redelivered command finds the
// order it created the first time.
type ProductOrder struct {
	ID         string
	SagaID     string
	CartID     string
	CustomerID string
	State      string
	Cart       []byte
	CreatedAt  time.Time
}

// NewOrder builds the order for a validated command.
func NewOrder(cmd CreateCommand, now time.Time) ProductOrder {
	return ProductOrder{
		ID: uuid.NewString(), SagaID: cmd.SagaID, CartID: cmd.CartID, CustomerID: cmd.CustomerID,
		State: StateAcknowledged, Cart: cmd.Cart, CreatedAt: now.UTC(),
	}
}
