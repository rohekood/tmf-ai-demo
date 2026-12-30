// Package domain holds the appointment and work order model: the slot calendar, the TMF646
// Appointment, the TMF697 WorkOrder and the rules that move them.
package domain

import (
	"errors"
	"fmt"
	"time"
)

// Appointment statuses (TMF646). A booking is confirmed at once; completing its work order
// completes it; cancelling it frees the slot (the partial unique index of migration 000004 only
// covers the statuses other than cancelled).
const (
	AppointmentConfirmed = "confirmed"
	AppointmentCompleted = "completed"
	AppointmentCancelled = "cancelled"
)

// Work order states (TMF697). A new work order is acknowledged.
const (
	WorkAcknowledged = "acknowledged"
	WorkInProgress   = "inProgress"
	WorkCompleted    = "completed"
	// WorkCancelled is set only by cancelling the appointment, never by PATCHing the work order.
	WorkCancelled = "cancelled"
)

// WorkTypeInstallation is the only work type of the first slice: the field installation.
const WorkTypeInstallation = "installation"

// Routing keys of the events the service publishes on ex.domain.workforce, each written to the
// outbox in the transaction of the change it reports.
const (
	EvtAppointmentBooked  = "evt.appointment.booked"
	EvtWorkOrderCreated   = "evt.workorder.created"
	EvtWorkOrderCompleted = "evt.workorder.completed"

	EvtAppointmentCancelled   = "evt.appointment.cancelled"
	EvtAppointmentRescheduled = "evt.appointment.rescheduled"
	EvtWorkOrderCancelled     = "evt.workorder.cancelled"
	EvtWorkOrderRescheduled   = "evt.workorder.rescheduled"

	// EvtWorkOrderAssigned and EvtAppointmentReassigned report a change of technician with the
	// slot unchanged (not a reschedule: consumers of the rescheduled keys do not see it).
	EvtWorkOrderAssigned     = "evt.workorder.assigned"
	EvtAppointmentReassigned = "evt.appointment.reassigned"
)

// Errors the repository and use cases report; the HTTP adapter maps each to a status.
var (
	ErrNotFound = errors.New("not found")
	// ErrSlotUnavailable is a booking for a slot no technician is free in (or the requested one is
	// not): somebody else got it first.
	ErrSlotUnavailable = errors.New("the time slot is no longer available")
	// ErrOrderAlreadyBooked is a booking for a product order that already has a live (not
	// cancelled) appointment: an order takes one installation visit at a time. Another time slot
	// or technician would not help, so a booking never retries after it.
	ErrOrderAlreadyBooked = errors.New("the order already has an appointment")
	// ErrAlreadyExists is a create of something that exists (a technician id in use).
	ErrAlreadyExists = errors.New("already exists")
	// ErrInvalidTransition is a work order state change the lifecycle does not allow.
	ErrInvalidTransition = errors.New("the change is not allowed in the current state")
	// ErrWorkforceUnavailable is a call to the field workforce system (WFM) that could not be
	// completed: it was not reachable, timed out, or answered with something transient. Nothing
	// was recorded; the caller may try again (HTTP 503).
	ErrWorkforceUnavailable = errors.New("the field workforce system is unavailable")
	// ErrNotSupported is an operation the configured workforce adapter does not offer, such as
	// editing the crew when a real WFM owns it.
	ErrNotSupported = errors.New("not supported by the configured workforce system")
)

// ValidationError reports input that breaks a rule of the model; Message names the field.
type ValidationError struct{ Message string }

func (e *ValidationError) Error() string { return e.Message }

// IsValidation reports whether err is (or wraps) a ValidationError.
func IsValidation(err error) bool {
	var v *ValidationError
	return errors.As(err, &v)
}

// Invalid builds a ValidationError.
func Invalid(format string, args ...any) error {
	return &ValidationError{Message: fmt.Sprintf(format, args...)}
}

// Appointment is a booked slot of one technician. The ids are opaque references: the service
// stores no name or street address of the customer.
type Appointment struct {
	ID           string
	TechnicianID string
	Start, End   time.Time
	Status       string
	CustomerID   string
	OrderID      string
	PlaceID      string
	// Place is the city and postcode the booking named (empty when none): the coarse area the
	// technician was chosen for, kept so a reschedule picks from the same area.
	Place       Place
	WorkOrderID string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// WorkOrder is the field job an appointment creates.
type WorkOrder struct {
	ID             string
	AppointmentID  string
	TechnicianID   string
	WorkType       string
	State          string
	ScheduledStart time.Time
	ScheduledEnd   time.Time
	OrderID        string
	CompletedAt    *time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// BookedSlot is a slot start a technician is booked in.
type BookedSlot struct {
	Start        time.Time
	TechnicianID string
}

// Transition returns the work order moved to target at now, and whether anything changed. A
// repeated move to the current state is a no-op (so completing twice publishes one event); moving
// back, or to a state the API does not set, is refused. A work order must be started (inProgress)
// before it can be completed: a job nobody started is not done. Neither can happen before the
// slot starts: a visit cannot begin or end before the time it was booked for, so now must not be
// before ScheduledStart (the field workforce system reports real visits, which are never early;
// docs/interfaces/external/wfm.md section 2.5).
func (w WorkOrder) Transition(target string, now time.Time) (WorkOrder, bool, error) {
	if target != WorkInProgress && target != WorkCompleted {
		return w, false, Invalid("state must be %s or %s", WorkInProgress, WorkCompleted)
	}
	if w.State == target {
		return w, false, nil
	}
	if w.State == WorkCompleted || w.State == WorkCancelled {
		return w, false, fmt.Errorf("%w: a %s work order cannot become %s", ErrInvalidTransition, w.State, target)
	}
	if target == WorkCompleted && w.State != WorkInProgress {
		return w, false, fmt.Errorf("%w: a work order in state %s must be %s before it is %s",
			ErrInvalidTransition, w.State, WorkInProgress, WorkCompleted)
	}
	if now.Before(w.ScheduledStart) {
		return w, false, fmt.Errorf("%w: a work order cannot be %s before its slot starts at %s",
			ErrInvalidTransition, target, w.ScheduledStart.UTC().Format(time.RFC3339))
	}
	w.State = target
	w.UpdatedAt = now
	if target == WorkCompleted {
		w.CompletedAt = &now
	}
	return w, true, nil
}

// Cancel returns the work order cancelled at now, and whether anything changed. Cancelling a
// cancelled work order is a no-op (so cancelling twice publishes one event); a completed one is
// done and cannot be cancelled. A job in progress may be cancelled (the visit is called off).
func (w WorkOrder) Cancel(now time.Time) (WorkOrder, bool, error) {
	switch w.State {
	case WorkCancelled:
		return w, false, nil
	case WorkCompleted:
		return w, false, fmt.Errorf("%w: a completed work order cannot be cancelled", ErrInvalidTransition)
	}
	w.State = WorkCancelled
	w.UpdatedAt = now
	return w, true, nil
}

// Reschedule returns the work order moved to the technician and slot. Only a work order nobody has
// started (acknowledged) moves: a job in progress, done or cancelled stays where it is.
func (w WorkOrder) Reschedule(technicianID string, start, end, now time.Time) (WorkOrder, error) {
	if w.State != WorkAcknowledged {
		return w, fmt.Errorf("%w: a %s work order cannot be rescheduled, only an %s one",
			ErrInvalidTransition, w.State, WorkAcknowledged)
	}
	w.TechnicianID, w.ScheduledStart, w.ScheduledEnd, w.UpdatedAt = technicianID, start, end, now
	return w, nil
}

// Assign returns the work order given to another technician. Only a work order nobody has
// started (acknowledged) is reassigned: a job in progress, done or cancelled keeps its technician.
// The caller has already checked that the work order does not already belong to the technician
// (that is a no-op, not an assignment) and that the technician can take the slot.
func (w WorkOrder) Assign(technicianID string, now time.Time) (WorkOrder, error) {
	if w.State != WorkAcknowledged {
		return w, fmt.Errorf("%w: a %s work order cannot be reassigned, only an %s one",
			ErrInvalidTransition, w.State, WorkAcknowledged)
	}
	w.TechnicianID, w.UpdatedAt = technicianID, now
	return w, nil
}
