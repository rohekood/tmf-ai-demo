package domain

import (
	"encoding/json"
	"errors"
	"time"
)

// ErrActiveSagaExists is returned by a repository when creating a saga would
// give a cart a second non-terminal saga (the single active slot is taken).
var ErrActiveSagaExists = errors.New("cart already has an active saga")

type SagaStatus string

const (
	SagaStatusPending      SagaStatus = "PENDING"
	SagaStatusInProgress   SagaStatus = "IN_PROGRESS"
	SagaStatusCompleted    SagaStatus = "COMPLETED"
	SagaStatusFailed       SagaStatus = "FAILED"
	SagaStatusCompensating SagaStatus = "COMPENSATING"
)

type SagaStep string

const (
	StepInit          SagaStep = "INIT"
	StepInventory     SagaStep = "INVENTORY"
	StepPayment       SagaStep = "PAYMENT"
	StepOrderCreation SagaStep = "ORDER_CREATION"
)

// IsTerminal reports whether the saga has finished (completed or failed) and
// no longer holds its cart. COMPENSATING is still in flight.
func (s SagaStatus) IsTerminal() bool {
	return s == SagaStatusCompleted || s == SagaStatusFailed
}

type SagaInstance struct {
	ID         string  `gorm:"primaryKey;type:uuid" json:"id"`
	CartID     string  `gorm:"not null;type:uuid" json:"cartId"`
	CustomerID *string `gorm:"type:uuid" json:"customerId"` // Pointer for NULL support
	// OrderID is the id of the order Order Management created for this saga,
	// recorded from evt.order.management.created. Set only once the saga is
	// COMPLETED; the saga query returns it so the UI can open the order.
	OrderID *string `gorm:"type:uuid" json:"orderId,omitempty"`
	// UserID is the user (X-User-ID) that started the saga. Provider replies
	// carry no user, so every later command and status event of the saga is
	// stamped with this one. Empty for sagas started without a user.
	UserID      string          `gorm:"type:text;not null;default:''" json:"-"`
	CurrentStep SagaStep        `gorm:"not null" json:"currentStep"`
	Status      SagaStatus      `gorm:"not null" json:"status"`
	Payload     json.RawMessage `gorm:"type:jsonb" json:"payload"`
	History     json.RawMessage `gorm:"type:jsonb" json:"history"`
	CreatedAt   time.Time       `json:"createdAt"`
	UpdatedAt   time.Time       `json:"updatedAt"`
}

func (SagaInstance) TableName() string {
	return "saga_instances"
}

type OutboxEvent struct {
	ID          string     `gorm:"primaryKey;type:uuid" json:"id"`
	Topic       string     `gorm:"not null" json:"topic"`
	Payload     []byte     `gorm:"type:jsonb;not null" json:"payload"`
	Headers     []byte     `gorm:"type:jsonb" json:"headers"`
	Status      string     `gorm:"default:'PENDING'" json:"status"`
	CreatedAt   time.Time  `json:"createdAt"`
	ProcessedAt *time.Time `json:"processedAt,omitempty"`
}

func (OutboxEvent) TableName() string {
	return "outbox_events"
}
