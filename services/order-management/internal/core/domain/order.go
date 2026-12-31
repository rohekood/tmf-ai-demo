// Package domain holds the Order Management entities and rules, free of any framework.
package domain

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// ProductOrder states (TMF622 ProductOrder.state): the order is acknowledged when the saga
// stores it and cancelled by cmd.order.management.cancel (a terminal state). An order of a
// checkout whose credit check was referred is stored held; the operator's review resumes it
// (inProgress) or rejects it (rejected, a terminal state).
const (
	StateAcknowledged = "acknowledged"
	StateCancelled    = "cancelled"
	StateHeld         = "held"
	StateInProgress   = "inProgress"
	StateRejected     = "rejected"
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
	// CompleteResultRejected: the order was rejected by the credit review, which is terminal.
	CompleteResultRejected = "rejected"
)

// Decisions of cmd.order.management.review.
const (
	DecisionApproved = "approved"
	DecisionRejected = "rejected"
)

// Results of cmd.order.management.review, as answered in evt.order.management.reviewed.
const (
	// ReviewResultApplied: the held order moved to the decided state.
	ReviewResultApplied = "applied"
	// ReviewResultAlreadyApplied: the decision had been taken already (a redelivery or a repeat);
	// nothing changed.
	ReviewResultAlreadyApplied = "already_applied"
	// ReviewResultConflict: the order is in a state the decision does not apply to (the opposite
	// decision was taken, or it was never held); nothing changed.
	ReviewResultConflict = "conflict"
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

// ErrNotCancellable is returned (wrapped, with the reason) when a cancel request names an order
// that is in a state, or has a fulfilment, that a cancel does not apply to: nothing changes.
var ErrNotCancellable = errors.New("order cannot be cancelled")

// CancelRequest is the cancel of a product order asked for over the API (TMF622 cancelProductOrder):
// the order and the requester's reason. Unlike CancelCommand (the saga's compensation, which has a
// saga and cancels whatever it names) it only applies to an order in a state RequestCancel allows.
type CancelRequest struct {
	OrderID string
	Reason  string
}

// RequestCancel decides what a cancel request does to order, the rule of the product order cancel:
//
//   - a cancelled order stays cancelled (CancelResultAlreadyCancelled, idempotent);
//   - a completed order, that is one whose checkout saga completed (payment authorised, inventory
//     reserved, evt.order.management.completed published, so decomposition is or will be under
//     way), is cancelled (CancelResultCancelled) unless its service order completed (once the
//     resources are allocated the cancel is a return, which is not built) or its installation visit
//     was completed (the technician has been);
//   - any other order is ErrNotCancellable: acknowledged and inProgress orders are still inside the
//     checkout saga, which a cancel would not stop (payment and inventory would be left behind), a
//     held order is decided by the review (reject), a rejected order is final.
func RequestCancel(order ProductOrder) (string, error) {
	if order.Kind == KindTermination {
		return "", fmt.Errorf("%w: it is a termination order, the products it ends cannot be taken back", ErrNotCancellable)
	}
	switch order.State {
	case StateCancelled:
		return CancelResultAlreadyCancelled, nil
	case StateCompleted:
		if f := order.Fulfilment; f != nil && f.State == FulfilmentCompleted {
			return "", fmt.Errorf("%w: its service order is completed (the resources are allocated), a return is not supported", ErrNotCancellable)
		}
		if order.Installation != nil {
			return "", fmt.Errorf("%w: it is installed (a technician completed the visit), a return is not supported", ErrNotCancellable)
		}
		return CancelResultCancelled, nil
	case StateHeld:
		return "", fmt.Errorf("%w: it is held for credit review, reject it with the review instead", ErrNotCancellable)
	}
	return "", fmt.Errorf("%w: it is %s, only a completed order can be cancelled", ErrNotCancellable, order.State)
}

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

// HoldCommand is cmd.order.management.hold: the cart payload plus its sagaId, for a checkout whose
// credit check was referred. The order is stored held and waits for a review.
type HoldCommand struct {
	CreateCommand
	// Reasons are Credit Check's reason codes for the referral.
	Reasons []string
}

// ReviewCommand is cmd.order.management.review: the operator's decision on a held order.
type ReviewCommand struct {
	OrderID  string
	Decision string
	// Reason is the operator's free-text note; it is carried in the answer only.
	Reason string
}

// Validate rejects a command that can never be processed: an orderId that is not a UUID (no order
// can have it) or a decision that is neither approved nor rejected.
func (c ReviewCommand) Validate() error {
	if _, err := uuid.Parse(c.OrderID); err != nil {
		return fmt.Errorf("%w: orderId %q is not a UUID", ErrInvalidCommand, c.OrderID)
	}
	if c.Decision != DecisionApproved && c.Decision != DecisionRejected {
		return fmt.Errorf("%w: decision %q is neither %q nor %q", ErrInvalidCommand, c.Decision, DecisionApproved, DecisionRejected)
	}
	return nil
}

// Review applies a review decision to an order in state: it returns the state the order is in
// afterwards and the result. Approving moves held to inProgress; rejecting moves held to rejected.
// Repeating a decision already taken changes nothing (an approval counts as taken for an order that
// went on to complete); anything else is a conflict and changes nothing.
func Review(state, decision string) (newState, result string) {
	switch {
	case state == StateHeld && decision == DecisionApproved:
		return StateInProgress, ReviewResultApplied
	case state == StateHeld && decision == DecisionRejected:
		return StateRejected, ReviewResultApplied
	case decision == DecisionApproved && (state == StateInProgress || state == StateCompleted),
		decision == DecisionRejected && state == StateRejected:
		return state, ReviewResultAlreadyApplied
	}
	return state, ReviewResultConflict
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
	// Kind is KindPurchase (the checkout saga's order) or KindTermination; empty reads as a purchase.
	Kind      string
	Cart      []byte
	CreatedAt time.Time
	// Fulfilment is the state of the order's service order as Service Ordering reported it; nil
	// until the first report. It never changes State (see Fulfilment).
	Fulfilment *Fulfilment
	// Installation is the field visit that completed the order's installation (the work order of
	// Appointment and Work Force Management); nil until reported. Like Fulfilment it never changes State.
	Installation *Installation
}

// NewOrder builds the order for a validated command.
func NewOrder(cmd CreateCommand, now time.Time) ProductOrder {
	return ProductOrder{
		ID: uuid.NewString(), SagaID: cmd.SagaID, CartID: cmd.CartID, CustomerID: cmd.CustomerID,
		State: StateAcknowledged, Cart: cmd.Cart, CreatedAt: now.UTC(),
	}
}

// NewHeldOrder builds the order for a validated hold command: acknowledged by the saga and held at
// once, so it is stored in state held.
func NewHeldOrder(cmd HoldCommand, now time.Time) ProductOrder {
	o := NewOrder(cmd.CreateCommand, now)
	o.State = StateHeld
	return o
}

// Service order states as Service Ordering publishes them (TMF641 ServiceOrderStateType), recorded
// on the product order as its fulfilment state.
const (
	FulfilmentAcknowledged = "acknowledged"
	FulfilmentInProgress   = "inProgress"
	FulfilmentCompleted    = "completed"
	FulfilmentFailed       = "failed"
	FulfilmentCancelled    = "cancelled"
)

// EvtFulfilmentChanged is the product order notification published when the recorded fulfilment
// state of an order moves (routing key on ex.domain.order).
const EvtFulfilmentChanged = "evt.order.management.fulfilment.changed"

// Results of recording a service order state (the outcome of one evt.service.order.state.changed).
const (
	// FulfilmentApplied: the state was recorded and the notification queued.
	FulfilmentApplied = "applied"
	// FulfilmentDuplicate: this service order is already in that state (a redelivery); nothing changed.
	FulfilmentDuplicate = "duplicate"
	// FulfilmentStale: the order is already further on (an older event arrived late), or the event
	// names another service order than the one recorded; nothing changed.
	FulfilmentStale = "stale"
)

// Fulfilment is the fulfilment of a product order: the state of its service order, recorded beside
// the order's own State and never replacing it. The order's State keeps its meaning (completed:
// the checkout saga completed, which triggers Product Inventory, Agreement and the decomposition
// that creates the service order), so the service order's progress cannot hold the flow back.
type Fulfilment struct {
	ServiceOrderID string
	State          string
	// Reason is the failure reason of a failed service order, or the cancellation reason.
	Reason string
	// At is the latest date the recorded event carried (a failed order carries no date of its own,
	// so its At is that of the state before).
	At time.Time
	// NothingToFulfil is set when the event that recorded this state said the service order has
	// nothing that will ever be fulfilled (no resource item that Service Ordering starts, or no
	// service item that Order Decomposition found): the state will not move on its own, so a
	// termination does not wait for it (CheckOriginal). The next recorded state replaces it.
	NothingToFulfil bool
}

// Fallout reports whether the fulfilment failed: the service order failed after the product order
// was accepted, so the order needs attention (recorded only; the fallout process is
// gap-025-assurance-sla-and-fallout).
func (f Fulfilment) Fallout() bool { return f.State == FulfilmentFailed }

// fulfilmentRank orders the service order states along its state machine (acknowledged, then
// inProgress, then one of the final states: completed, failed, cancelled), 0 for an unknown state.
func fulfilmentRank(state string) int {
	switch state {
	case FulfilmentAcknowledged:
		return 1
	case FulfilmentInProgress:
		return 2
	case FulfilmentCompleted, FulfilmentFailed, FulfilmentCancelled:
		return 3
	}
	return 0
}

// FulfilmentCommand is evt.service.order.state.changed: one state of a service order.
type FulfilmentCommand struct {
	ServiceOrderID string
	// OrderID is the product order id: the service order's orderId, else its externalId.
	OrderID string
	State   string
	Reason  string
	// At is the latest date the event carries.
	At time.Time
	// NothingToFulfil is the event's nothingToFulfil flag (see Fulfilment).
	NothingToFulfil bool
}

// Validate rejects an event that can never be processed: ids that are not UUIDs (no product order
// can have such an externalId), a state outside the service order's, or no date.
func (c FulfilmentCommand) Validate() error {
	if _, err := uuid.Parse(c.ServiceOrderID); err != nil {
		return fmt.Errorf("%w: serviceOrder.id %q is not a UUID", ErrInvalidCommand, c.ServiceOrderID)
	}
	if _, err := uuid.Parse(c.OrderID); err != nil {
		return fmt.Errorf("%w: serviceOrder.externalId %q is not a UUID", ErrInvalidCommand, c.OrderID)
	}
	if fulfilmentRank(c.State) == 0 {
		return fmt.Errorf("%w: serviceOrder.state %q is unknown", ErrInvalidCommand, c.State)
	}
	if c.At.IsZero() {
		return fmt.Errorf("%w: serviceOrder.orderDate is missing", ErrInvalidCommand)
	}
	return nil
}

// ApplyFulfilment decides what an event does to the fulfilment recorded so far (nil: none yet).
// It is idempotent on (service order id, state) and ordered: the service order's states only move
// forward along its state machine, so an event for a state at or behind the recorded one is not
// applied (FulfilmentDuplicate for the same state, FulfilmentStale for an older or a conflicting
// final one) whatever order the events arrive in. The rank, not the dates, decides: a failed
// service order has no date of its own, so its event could not be told from the in-progress one
// by date.
func ApplyFulfilment(current *Fulfilment, c FulfilmentCommand) string {
	switch {
	case current == nil:
		return FulfilmentApplied
	case current.ServiceOrderID != c.ServiceOrderID:
		// Another service order replaces only a failed one, and only a newer one: Service Ordering
		// places a retry for the product order (a new service order, its own externalId) when the
		// fallout ticket is resolved with retry. The date tells it from the events of the failed order
		// (or of an earlier retry) delivered again or late, which are not newer than what is recorded.
		if current.State == FulfilmentFailed && c.At.After(current.At) {
			return FulfilmentApplied
		}
		return FulfilmentStale
	case current.State == c.State:
		return FulfilmentDuplicate
	case fulfilmentRank(c.State) > fulfilmentRank(current.State):
		return FulfilmentApplied
	}
	return FulfilmentStale
}

// EvtInstallationCompleted is the product order notification published when the installation visit
// of an order is recorded (routing key on ex.domain.order).
const EvtInstallationCompleted = "evt.order.management.installation.completed"

// Results of recording a completed work order.
const (
	// InstallationApplied: the visit was recorded and the notification queued.
	InstallationApplied = "applied"
	// InstallationDuplicate: this work order is already recorded (a redelivery); nothing changed.
	InstallationDuplicate = "duplicate"
	// InstallationOther: another work order of the order is recorded already (the first completed
	// visit stands); nothing changed.
	InstallationOther = "other"
)

// WorkOrderStateCompleted is the state of a completed work order in evt.workorder.completed.
const WorkOrderStateCompleted = "completed"

// Installation is the installation of a product order: the work order whose completion
// (evt.workorder.completed) recorded the visit, recorded beside the order's State and Fulfilment.
type Installation struct {
	WorkOrderID string
	// CompletedAt is the completion date the work order event carries.
	CompletedAt time.Time
}

// InstallationCommand is evt.workorder.completed: one completed field work order.
type InstallationCommand struct {
	WorkOrderID string
	// AppointmentID is the appointment the work order belongs to (carried into the notification).
	AppointmentID string
	// OrderID is the work order's productOrderId: empty for a visit booked by hand for no order.
	OrderID     string
	State       string
	CompletedAt time.Time
}

// Validate rejects an event that can never be processed: a work order id that is not a UUID, a
// state other than completed, or no completion date. An empty or non-UUID order id is not invalid
// (see ForOrder): the visit just is not one of a product order's.
func (c InstallationCommand) Validate() error {
	if _, err := uuid.Parse(c.WorkOrderID); err != nil {
		return fmt.Errorf("%w: workOrder.id %q is not a UUID", ErrInvalidCommand, c.WorkOrderID)
	}
	if c.State != WorkOrderStateCompleted {
		return fmt.Errorf("%w: workOrder.state %q is not completed", ErrInvalidCommand, c.State)
	}
	if c.CompletedAt.IsZero() {
		return fmt.Errorf("%w: workOrder.completionDate is missing", ErrInvalidCommand)
	}
	return nil
}

// ForOrder reports whether the work order belongs to a product order of this service: a visit
// booked by hand names none, or one that is no UUID, and is none of this service's business.
func (c InstallationCommand) ForOrder() bool {
	_, err := uuid.Parse(c.OrderID)
	return err == nil
}

// ApplyInstallation decides what a completed work order does to the installation recorded so far
// (nil: none yet). It is idempotent on the work order id, and the first completed visit stands: a
// second work order of the same order (an appointment cancelled and booked again cannot complete
// twice, but two bookings of one order could) is InstallationOther.
func ApplyInstallation(current *Installation, c InstallationCommand) string {
	switch {
	case current == nil:
		return InstallationApplied
	case current.WorkOrderID == c.WorkOrderID:
		return InstallationDuplicate
	}
	return InstallationOther
}
