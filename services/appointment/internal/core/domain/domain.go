// Package domain holds the appointment and work order model: the slot calendar, the TMF646
// Appointment, the TMF697 WorkOrder and the rules that move them.
package domain

import (
	"errors"
	"fmt"
	"time"
)

// Appointment statuses (TMF646). A booking is confirmed at once; completing its work order
// completes it.
const (
	AppointmentConfirmed = "confirmed"
	AppointmentCompleted = "completed"
)

// Work order states (TMF697). A new work order is acknowledged.
const (
	WorkAcknowledged = "acknowledged"
	WorkInProgress   = "inProgress"
	WorkCompleted    = "completed"
)

// WorkTypeInstallation is the only work type of the first slice: the field installation.
const WorkTypeInstallation = "installation"

// Routing keys of the events the service publishes on ex.domain.workforce, each written to the
// outbox in the transaction of the change it reports.
const (
	EvtAppointmentBooked  = "evt.appointment.booked"
	EvtWorkOrderCreated   = "evt.workorder.created"
	EvtWorkOrderCompleted = "evt.workorder.completed"
)

// Errors the repository and use cases report; the HTTP adapter maps each to a status.
var (
	ErrNotFound = errors.New("not found")
	// ErrSlotUnavailable is a booking for a slot no technician is free in (or the requested one is
	// not): somebody else got it first.
	ErrSlotUnavailable = errors.New("the time slot is no longer available")
	// ErrInvalidTransition is a work order state change the lifecycle does not allow.
	ErrInvalidTransition = errors.New("the work order state change is not allowed")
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

// Technician is a field technician who can hold one appointment per slot.
type Technician struct {
	ID   string
	Name string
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
	WorkOrderID  string
	CreatedAt    time.Time
	UpdatedAt    time.Time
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
// before it can be completed: a job nobody started is not done. There is deliberately no
// "not before the slot starts" rule: the demo has no technician app and its slots lie in the
// future, so such a rule would make completion impossible to drive (see docs/ARCHITECTURE.md).
func (w WorkOrder) Transition(target string, now time.Time) (WorkOrder, bool, error) {
	if target != WorkInProgress && target != WorkCompleted {
		return w, false, Invalid("state must be %s or %s", WorkInProgress, WorkCompleted)
	}
	if w.State == target {
		return w, false, nil
	}
	if w.State == WorkCompleted {
		return w, false, fmt.Errorf("%w: a completed work order cannot become %s", ErrInvalidTransition, target)
	}
	if target == WorkCompleted && w.State != WorkInProgress {
		return w, false, fmt.Errorf("%w: a work order in state %s must be %s before it is %s",
			ErrInvalidTransition, w.State, WorkInProgress, WorkCompleted)
	}
	w.State = target
	w.UpdatedAt = now
	if target == WorkCompleted {
		w.CompletedAt = &now
	}
	return w, true, nil
}
