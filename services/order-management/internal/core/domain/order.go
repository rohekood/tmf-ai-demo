// Package domain holds the Order Management entities and rules, free of any framework.
package domain

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// ProductOrder states (TMF622 ProductOrder.state). Only the first is reached today: the order
// is acknowledged when the saga stores it, and cancel (gap-005-order-management-cancel-handler)
// will add the cancelled state.
const (
	StateAcknowledged = "acknowledged"
)

// ErrInvalidCommand marks a create command that can never be processed, however often it is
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
