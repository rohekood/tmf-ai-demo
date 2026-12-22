package domain

import (
	"time"

	"github.com/google/uuid"
)

// Order Statuses
const (
	OrderStatusNew       = "NEW"
	OrderStatusPending   = "PENDING"
	OrderStatusReserved  = "INVENTORY_RESERVED"
	OrderStatusPaid      = "PAID"
	OrderStatusCompleted = "COMPLETED"
	OrderStatusFailed    = "FAILED"
	OrderStatusCancelled = "CANCELLED"
)

type Order struct {
	ID         uuid.UUID
	CustomerID string
	Status     string
	TotalPrice float64
	Items      []OrderItem
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

type OrderItem struct {
	ID                uuid.UUID
	OrderID           uuid.UUID
	ProductOfferingID string
	Quantity          int
	Price             float64
}

// Commands
type SubmitOrderCommand struct {
	// SagaID is the saga identifier issued by the BFF; POCV adopts it so the
	// caller can query the saga by the id it already holds. Optional.
	SagaID     string         `json:"sagaId,omitempty"`
	CartID     string         `json:"cartId"`
	CustomerID string         `json:"customerId"`
	Items      []OrderItemDTO `json:"items"`
}

type OrderItemDTO struct {
	ProductOfferingID string  `json:"productOfferingId"`
	Quantity          int     `json:"quantity"`
	Price             float64 `json:"price"`
}

// Integration Commands (emitted by Saga)
type ReserveInventoryCommand struct {
	OrderID string         `json:"orderId"`
	Items   []OrderItemDTO `json:"items"`
}

// Events
type OrderCreatedEvent struct {
	OrderID    string    `json:"orderId"`
	CustomerID string    `json:"customerId"`
	Status     string    `json:"status"`
	Timestamp  time.Time `json:"timestamp"`
}

type OrderCompletedEvent struct {
	OrderID string `json:"orderId"`
}

type OrderFailedEvent struct {
	OrderID string `json:"orderId"`
	Reason  string `json:"reason"`
}
