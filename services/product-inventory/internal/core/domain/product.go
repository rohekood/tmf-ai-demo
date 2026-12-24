// Package domain holds the Product Inventory entities and rules, free of any framework.
package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
)

// Product statuses (TMF637 Product.status). A product is created when its order completes; the
// later states (active once fulfilment finishes, terminated, ...) come with the fulfilment
// components of the order-to-cash scope.
const (
	StatusCreated = "created"
)

// SagaCompleted is the status of evt.order.saga.status.changed that marks an order as completed:
// the checkout saga has reserved the resources, authorised the payment and created the order.
const SagaCompleted = "COMPLETED"

// ErrInvalidEvent marks an event that can never be processed, however often it is redelivered:
// the caller dead-letters it instead of retrying.
var ErrInvalidEvent = errors.New("invalid order event")

// ErrOrderNotFound is returned by the order source when the completed order does not exist.
var ErrOrderNotFound = errors.New("order not found")

// ErrOrderRejected is returned by the order source when Order Management answers with a client
// error that retrying cannot change (any 4xx but 404, 408 and 429).
var ErrOrderRejected = errors.New("order rejected by order management")

// ErrNotFound is returned when no product has the requested id.
var ErrNotFound = errors.New("product not found")

// OrderCompletedEvent is evt.order.saga.status.changed: the checkout saga's status, and the id of
// the order once Order Management created it.
type OrderCompletedEvent struct {
	SagaID  string
	OrderID string
	Status  string
}

// Validate rejects a COMPLETED event whose orderId is not a UUID: there is no order to read the
// products from. Events of any other status are never validated, they are ignored.
func (e OrderCompletedEvent) Validate() error {
	if _, err := uuid.Parse(e.OrderID); err != nil {
		return fmt.Errorf("%w: orderId %q is not a UUID", ErrInvalidEvent, e.OrderID)
	}
	return nil
}

// PendingOrder is a completed order whose products are still to be created: the first attempt
// failed in a way that may pass (Order Management down, the database unavailable).
type PendingOrder struct {
	OrderID   string
	SagaID    string
	LastError string
	CreatedAt time.Time
}

// Permanent reports whether err can never pass however often the order is retried.
func Permanent(err error) bool {
	return errors.Is(err, ErrInvalidEvent) || errors.Is(err, ErrOrderNotFound) || errors.Is(err, ErrOrderRejected)
}

// Order is what Product Inventory needs from a completed ProductOrder: who ordered and what.
type Order struct {
	ID         string
	SagaID     string
	CustomerID string
	// Items are the order's product order items as a JSON array, exactly as the order holds them.
	Items []byte
}

// Product is one TMF637 product owned by a customer: one per order item.
type Product struct {
	ID      string
	OrderID string
	// OrderItemID identifies the item inside its order; with OrderID it is unique, so a redelivered
	// event creates nothing twice.
	OrderItemID string
	SagaID      string
	CustomerID  string
	OfferingID  string
	Quantity    int
	Status      string
	CreatedAt   time.Time
}

// ProductsOf builds the products of a completed order, one per item. An item's id is the order
// item's own id, else its position, so the key is stable across redeliveries. An order whose
// items are not a JSON array of objects can never yield products (ErrInvalidEvent).
func ProductsOf(o Order, now time.Time) ([]Product, error) {
	var items []struct {
		ID         string `json:"id"`
		OfferingID string `json:"offeringId"`
		Quantity   int    `json:"quantity"`
	}
	if len(o.Items) > 0 {
		if err := json.Unmarshal(o.Items, &items); err != nil {
			return nil, fmt.Errorf("%w: order %s items: %v", ErrInvalidEvent, o.ID, err)
		}
	}
	products := make([]Product, len(items))
	for i, it := range items {
		itemID := it.ID
		if itemID == "" {
			itemID = strconv.Itoa(i)
		}
		qty := it.Quantity
		if qty < 1 {
			qty = 1
		}
		products[i] = Product{
			ID: uuid.NewString(), OrderID: o.ID, OrderItemID: itemID, SagaID: o.SagaID,
			CustomerID: o.CustomerID, OfferingID: it.OfferingID, Quantity: qty,
			Status: StatusCreated, CreatedAt: now.UTC(),
		}
	}
	return products, nil
}
