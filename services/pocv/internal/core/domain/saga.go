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
	// SagaStatusHeld is a checkout whose credit check was referred: Order Management stored its
	// order held (TMF622) and the saga waits for an operator's review, which resumes it
	// (IN_PROGRESS at INVENTORY) or fails it. It is not terminal (the cart's slot stays taken),
	// not pending and not monitored: it waits for a person, not for a provider, so it never times out.
	SagaStatusHeld SagaStatus = "HELD"
	// SagaStatusTimedOut is terminal: the saga stayed pending past the timeout, the
	// TimeoutMonitor gave up on it and queued the compensation (see usecase.TimeoutMonitor).
	SagaStatusTimedOut SagaStatus = "TIMED_OUT"
)

type SagaStep string

const (
	StepInit SagaStep = "INIT"
	// StepOrderHold is the first step of a referred checkout: Order Management stores the order
	// held (cmd.order.management.hold / evt.order.management.held). The saga then waits HELD.
	StepOrderHold     SagaStep = "ORDER_HOLD"
	StepInventory     SagaStep = "INVENTORY"
	StepPayment       SagaStep = "PAYMENT"
	StepOrderCreation SagaStep = "ORDER_CREATION"
)

// IsTerminal reports whether the saga has finished (completed, failed or timed
// out) and no longer holds its cart. COMPENSATING is still in flight.
func (s SagaStatus) IsTerminal() bool {
	return s == SagaStatusCompleted || s == SagaStatusFailed || s == SagaStatusTimedOut
}

// PendingStatuses are the states in which a saga waits for a provider reply to a
// forward step.
func PendingStatuses() []SagaStatus {
	return []SagaStatus{SagaStatusPending, SagaStatusInProgress}
}

// MonitoredStatuses are the states the TimeoutMonitor watches: the pending ones
// plus COMPENSATING (waiting for the inventory release confirmation). They match
// the predicate of idx_saga_instances_pending_updated (migration 000009).
func MonitoredStatuses() []SagaStatus {
	return append(PendingStatuses(), SagaStatusCompensating)
}

// IsPending reports whether the saga is waiting for a provider reply.
func (s SagaStatus) IsPending() bool {
	return s == SagaStatusPending || s == SagaStatusInProgress
}

type SagaInstance struct {
	ID         string  `json:"id"`
	CartID     string  `json:"cartId"`
	CustomerID *string `json:"customerId"` // Pointer for NULL support
	// OrderID is the id of the order Order Management created for this saga,
	// recorded from evt.order.management.created. Set only once the saga is
	// COMPLETED; the saga query returns it so the UI can open the order.
	OrderID *string `json:"orderId,omitempty"`
	// UserID is the user (X-User-ID) that started the saga. Provider replies
	// carry no user, so every later command and status event of the saga is
	// stamped with this one. Empty for sagas started without a user.
	UserID      string          `json:"-"`
	CurrentStep SagaStep        `json:"currentStep"`
	Status      SagaStatus      `json:"status"`
	Payload     json.RawMessage `json:"payload"`
	History     json.RawMessage `json:"history"`
	// CompensationAttempts counts the release re-sends of the TimeoutMonitor for
	// a COMPENSATING saga (the first send is not counted).
	CompensationAttempts int       `json:"-"`
	CreatedAt            time.Time `json:"createdAt"`
	UpdatedAt            time.Time `json:"updatedAt"`
}

type OutboxEvent struct {
	ID          string     `json:"id"`
	Topic       string     `json:"topic"`
	Payload     []byte     `json:"payload"`
	Headers     []byte     `json:"headers"`
	Status      string     `json:"status"`
	CreatedAt   time.Time  `json:"createdAt"`
	ProcessedAt *time.Time `json:"processedAt,omitempty"`
}
