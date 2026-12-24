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

// ErrInvalidEvent marks an event that can never be processed, however often it is redelivered:
// the caller dead-letters it instead of retrying.
var ErrInvalidEvent = errors.New("invalid order event")

// ErrNotFound is returned when no product has the requested id.
var ErrNotFound = errors.New("product not found")

// OrderCompletedEvent is evt.order.management.completed (docs/interfaces/order-management.json):
// the order Order Management completed, with the customer and the items it carries.
type OrderCompletedEvent struct {
	SagaID     string
	OrderID    string
	CustomerID string
	// Items are the order's product order items as a JSON array, exactly as the event carries them.
	Items []byte
}

// Validate rejects an event whose orderId is not a UUID: no product could be keyed to it.
func (e OrderCompletedEvent) Validate() error {
	if _, err := uuid.Parse(e.OrderID); err != nil {
		return fmt.Errorf("%w: orderId %q is not a UUID", ErrInvalidEvent, e.OrderID)
	}
	return nil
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
// item's own id, else its position, so the key is stable across redeliveries. An event whose
// items are not a JSON array of objects can never yield products (ErrInvalidEvent).
func ProductsOf(o OrderCompletedEvent, now time.Time) ([]Product, error) {
	var items []struct {
		ID         string `json:"id"`
		OfferingID string `json:"offeringId"`
		Quantity   int    `json:"quantity"`
	}
	if len(o.Items) > 0 {
		if err := json.Unmarshal(o.Items, &items); err != nil {
			return nil, fmt.Errorf("%w: order %s items: %v", ErrInvalidEvent, o.OrderID, err)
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
			ID: uuid.NewString(), OrderID: o.OrderID, OrderItemID: itemID, SagaID: o.SagaID,
			CustomerID: o.CustomerID, OfferingID: it.OfferingID, Quantity: qty,
			Status: StatusCreated, CreatedAt: now.UTC(),
		}
	}
	return products, nil
}
