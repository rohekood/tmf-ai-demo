package domain

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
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
	UserID string `json:"-"`
	// PaymentMethodToken is the provider token of the customer's payment method, kept from the
	// checkout command until the PAYMENT step sends it to Account Payment (the HELD wait of a
	// credit review can sit between the two), then cleared; a saga that ends before that keeps none
	// (the repository drops it when the saga is terminal). Never in the saga query, the status
	// events or a log (json "-"; mask it with paymenttoken.Mask).
	PaymentMethodToken string          `json:"-"`
	CurrentStep        SagaStep        `json:"currentStep"`
	Status             SagaStatus      `json:"status"`
	Payload            json.RawMessage `json:"payload"`
	History            json.RawMessage `json:"history"`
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

// sagaWire is SagaInstance without its MarshalJSON method, so MarshalJSON can embed it.
type sagaWire SagaInstance

// MarshalJSON is the saga query's reply (query.pocv.saga.get): the saga plus failureReason, the
// reason a FAILED saga ended (see FailureReason), and declineReason, why its payment was declined
// (see DeclineReason). Nothing is stored for it: it is derived from the
// history, so it reads the same for sagas that failed before it existed.
func (s SagaInstance) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		sagaWire
		FailureReason string `json:"failureReason,omitempty"`
		DeclineReason string `json:"declineReason,omitempty"`
	}{sagaWire(s), s.FailureReason(), s.DeclineReason()})
}

// FailureReason is the reason code a FAILED saga ended with: the reason of the newest history entry
// that has one (CREDIT_REVIEW_REJECTED, CREDIT_REVIEW_CONFLICT, a refused quote handover's reason).
// It is empty for a saga that is not FAILED or whose history names no reason.
func (s SagaInstance) FailureReason() string {
	if s.Status != SagaStatusFailed {
		return ""
	}
	var entries []map[string]any
	_ = json.Unmarshal(s.History, &entries)
	for i := len(entries) - 1; i >= 0; i-- {
		if reason, ok := entries[i]["reason"].(string); ok && reason != "" {
			return reason
		}
	}
	return ""
}

// declineReasonPattern is the shape of a payment decline code (BillingAccountNotActive,
// AmountAboveThreshold...): a word of letters and digits. Anything else is not a code.
var declineReasonPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,63}$`)

// NormalizeDeclineReason returns the decline reason of evt.payment.transaction.declined if it is
// code-shaped, else "" (missing, free text, too long): such a reply keeps the generic
// PAYMENT_FAILED with no declineReason, and nothing but a code is ever stored or exposed.
func NormalizeDeclineReason(raw string) string {
	raw = strings.TrimSpace(raw)
	if !declineReasonPattern.MatchString(raw) {
		return ""
	}
	return raw
}

// DeclineReason is why a FAILED saga's payment was declined, the provider's decline code (for
// example AmountAboveThreshold, BillingAccountNotActive), from the newest history entry that has a
// declineReason. It is empty for a saga that is not FAILED, did not fail on a decline, or failed
// before the reason was recorded (failureReason is PAYMENT_FAILED either way).
func (s SagaInstance) DeclineReason() string {
	if s.Status != SagaStatusFailed {
		return ""
	}
	var entries []map[string]any
	_ = json.Unmarshal(s.History, &entries)
	for i := len(entries) - 1; i >= 0; i-- {
		if reason, ok := entries[i]["declineReason"].(string); ok && reason != "" {
			return reason
		}
	}
	return ""
}
