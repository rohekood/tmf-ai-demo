// Package ports declares what the use case needs from the outside (storage, transactions,
// events) and what the HTTP adapter needs from the use case.
package ports

import (
	"context"
	"time"

	"tmf/pkg/erasure"
	"tmf/services/appointment/internal/core/domain"
)

// AppointmentFilter selects and pages appointments. An empty string matches everything.
type AppointmentFilter struct {
	OrderID string
	Status  string
	// CustomerID limits the page to one customer's appointments (the customer an appointment was
	// booked for).
	CustomerID string
	Offset     int
	Limit      int
}

// WorkOrderFilter selects and pages work orders. An empty string matches everything.
type WorkOrderFilter struct {
	OrderID       string
	State         string
	AppointmentID string
	Offset        int
	Limit         int
}

// Repository stores technicians, appointments and work orders. Not found is domain.ErrNotFound;
// an appointment for a technician and slot that is already booked is domain.ErrSlotUnavailable,
// decided by the database's unique constraint, never by a read-then-write check.
type Repository interface {
	// ListTechnicians returns every technician, by id, with shifts and coverage areas.
	ListTechnicians(ctx context.Context) ([]domain.Technician, error)
	GetTechnician(ctx context.Context, id string) (*domain.Technician, error)
	// LockTechnicianShared reads one technician with their shifts and areas and locks the row
	// FOR SHARE for the transaction (domain.ErrNotFound when there is none; it needs a
	// transaction). UpdateTechnician takes the same row FOR UPDATE, so a booking or reschedule
	// that re-checks availability on this read cannot be overtaken by a shift edit before it commits.
	LockTechnicianShared(ctx context.Context, id string) (*domain.Technician, error)
	// CreateTechnician inserts a technician with its shifts and areas (domain.ErrAlreadyExists when
	// the id is taken). It needs a transaction.
	CreateTechnician(ctx context.Context, t *domain.Technician) error
	// UpdateTechnician replaces the name, shifts and areas of a technician (domain.ErrNotFound when
	// there is none). It locks the technician row, so concurrent updates serialise. It needs a
	// transaction.
	UpdateTechnician(ctx context.Context, t *domain.Technician) error
	// BookedSlots returns the bookings whose slot starts in [from, to).
	BookedSlots(ctx context.Context, from, to time.Time) ([]domain.BookedSlot, error)
	// CreateAppointment inserts the appointment and its work order together (it fills in
	// appointment.WorkOrderID).
	CreateAppointment(ctx context.Context, a *domain.Appointment, w *domain.WorkOrder) error
	GetAppointment(ctx context.Context, id string) (*domain.Appointment, error)
	// ListAppointments returns the requested page and the number of matches.
	ListAppointments(ctx context.Context, f AppointmentFilter) ([]*domain.Appointment, int, error)
	GetWorkOrder(ctx context.Context, id string) (*domain.WorkOrder, error)
	// LockWorkOrder reads the work order FOR UPDATE: it needs a transaction, and concurrent
	// changes of the same work order queue behind it.
	LockWorkOrder(ctx context.Context, id string) (*domain.WorkOrder, error)
	ListWorkOrders(ctx context.Context, f WorkOrderFilter) ([]*domain.WorkOrder, int, error)
	// LockWorkOrderByAppointment reads the work order of the appointment FOR UPDATE, as
	// LockWorkOrder does: cancel, reschedule and completion all take this lock first, so they
	// serialise per appointment and can never deadlock on the two rows.
	LockWorkOrderByAppointment(ctx context.Context, appointmentID string) (*domain.WorkOrder, error)
	// UpdateWorkOrder writes the state, technician, schedule, completion time and update time.
	UpdateWorkOrder(ctx context.Context, w *domain.WorkOrder) error
	// SetAppointmentStatus changes the status of an appointment.
	SetAppointmentStatus(ctx context.Context, id, status string, at time.Time) error
	// MoveAppointment gives the appointment another technician and slot. A technician and slot
	// that already hold a live appointment is domain.ErrSlotUnavailable (the same unique index
	// as CreateAppointment).
	MoveAppointment(ctx context.Context, id, technicianID string, start, end, at time.Time) error
}

// TransactionManager runs fn in one database transaction, attributed to the user in ctx.
type TransactionManager interface {
	Run(ctx context.Context, fn func(ctx context.Context) error) error
}

// EventPublisher records the service's events. It is called inside the transaction of the change
// and must write them there (the transactional outbox).
type EventPublisher interface {
	PublishAppointmentBooked(ctx context.Context, a domain.Appointment) error
	PublishWorkOrderCreated(ctx context.Context, w domain.WorkOrder) error
	PublishWorkOrderCompleted(ctx context.Context, w domain.WorkOrder) error
	PublishAppointmentCancelled(ctx context.Context, a domain.Appointment) error
	// PublishAppointmentRescheduled carries the appointment as it is now and the one it was.
	PublishAppointmentRescheduled(ctx context.Context, a, previous domain.Appointment) error
	PublishWorkOrderCancelled(ctx context.Context, w domain.WorkOrder) error
	// PublishAppointmentCancelledAnonymised and PublishWorkOrderCancelledAnonymised record the same
	// two events for a visit cancelled by a customer erase: the ids, the technician, the slot and the
	// new state, and no customer, order or place (the body is built without them, and is marked
	// anonymised so the erase's outbox scrub leaves it).
	PublishAppointmentCancelledAnonymised(ctx context.Context, a domain.Appointment) error
	PublishWorkOrderCancelledAnonymised(ctx context.Context, w domain.WorkOrder) error
	PublishWorkOrderRescheduled(ctx context.Context, w domain.WorkOrder) error
	// PublishWorkOrderAssigned carries the work order as it is now and the technician it left.
	PublishWorkOrderAssigned(ctx context.Context, w domain.WorkOrder, previousTechnicianID string) error
	// PublishAppointmentReassigned carries the appointment as it is now and the one it was.
	PublishAppointmentReassigned(ctx context.Context, a, previous domain.Appointment) error
}

// DispatchRequest is a work order as the field workforce system (WFM) receives it: the job, where
// and when it is, and who does it. The ids are opaque references; there is no name or street.
// WorkOrderID is the idempotency key (docs/interfaces/external/wfm.md section 3).
type DispatchRequest struct {
	WorkOrderID   string
	AppointmentID string
	TechnicianID  string
	WorkType      string
	// Start and End are the booked slot, in UTC.
	Start, End time.Time
	CustomerID string
	OrderID    string
	PlaceID    string
	// Place is the city and postcode the appointment named (the zero Place when none).
	Place domain.Place
	// UpdatedAt orders the versions of one work order: the provider ignores a request older than
	// the latest it holds for the same WorkOrderID.
	UpdatedAt time.Time
}

// Workforce is the field workforce management system (WFM): the external system that owns the
// technicians, their shifts and coverage areas, and carries out the work orders. The platform
// asks it who can take a slot (Technicians, Technician, TechnicianForBooking) and hands it the
// jobs (Dispatch, CancelDispatch). What comes back from the field, a visit started or completed,
// enters through Scheduling.ChangeWorkOrderState (the inbound status update). The contract is
// docs/interfaces/external/wfm.md; the stand-in adapter is internal/adapter/workforce/standin and
// internal/core/ports/workforcecontract is the test every adapter must pass.
//
// Every method honours ctx (cancellation and deadline). A definite refusal is the documented
// error (domain.ErrNotFound, domain.ErrSlotUnavailable, a domain.ValidationError); any error
// wrapping domain.ErrWorkforceUnavailable means "could not ask or could not complete", nothing
// was recorded and the caller may retry. Nothing is ever called with a technician or work order
// the platform did not create or read from the provider.
type Workforce interface {
	// Technicians returns every technician the provider offers, by id, with the shifts and
	// coverage areas in force.
	Technicians(ctx context.Context) ([]domain.Technician, error)
	// Technician returns one (domain.ErrNotFound when the provider has none with that id).
	Technician(ctx context.Context, id string) (*domain.Technician, error)
	// TechnicianForBooking is Technician for the last check before a booking, reschedule or
	// reassignment commits. It is called inside the transaction of the change: an adapter whose
	// roster is local holds the entry stable until that transaction ends; an external one returns
	// the current answer. The platform's own unique index on technician and slot decides a race
	// between two bookings either way.
	TechnicianForBooking(ctx context.Context, id string) (*domain.Technician, error)
	// Dispatch sends the work order to the provider, or replaces the version it holds (same
	// WorkOrderID: idempotent). A technician the provider cannot give the slot to is
	// domain.ErrSlotUnavailable. It is called before the change commits, so a failure rolls the
	// change back.
	Dispatch(ctx context.Context, d DispatchRequest) error
	// CancelDispatch withdraws the work order from the provider. Withdrawing one the provider does
	// not hold, or has already withdrawn, succeeds (idempotent).
	CancelDispatch(ctx context.Context, workOrderID string) error
}

// SearchRequest is a TMF646 searchTimeSlot: the zero times mean "from now" and "to the horizon".
type SearchRequest struct {
	From, To time.Time
	// Place restricts the slots to technicians covering it; the zero Place matches only technicians covering "*".
	Place domain.Place
}

// AvailableSlot is a slot with at least one free technician (one on shift in it, covering the
// searched place, and not booked).
type AvailableSlot struct {
	domain.Slot
	// Free is how many technicians can still be booked in it.
	Free int
}

// BookingRequest is a TMF646 appointment to create. TechnicianID is optional: empty books
// whichever technician is free.
type BookingRequest struct {
	Start, End   time.Time
	TechnicianID string
	CustomerID   string
	OrderID      string
	PlaceID      string
	// Place is the city and postcode the technician must cover; the zero Place matches only technicians covering "*".
	Place domain.Place
}

// RescheduleRequest moves an appointment to another bookable slot. TechnicianID is optional:
// empty keeps the current technician if free in the new slot, else takes the first free one.
type RescheduleRequest struct {
	Start, End   time.Time
	TechnicianID string
}

// OrderCancellation is what the consumer of evt.order.management.cancelled needs from the use
// case (Scheduling implements it next to the REST operations).
type OrderCancellation interface {
	// CancelForOrder cancels every live appointment of the product order (with its work order), as
	// Cancel does for one. It is idempotent: an order with none left changes nothing. An empty
	// orderID is a validation error.
	CancelForOrder(ctx context.Context, orderID string) error
}

// Scheduling is the use case the HTTP adapter calls.
type Scheduling interface {
	SearchTimeSlots(ctx context.Context, r SearchRequest) ([]AvailableSlot, error)
	Book(ctx context.Context, r BookingRequest) (*domain.Appointment, *domain.WorkOrder, error)
	GetAppointment(ctx context.Context, id string) (*domain.Appointment, error)
	ListAppointments(ctx context.Context, f AppointmentFilter) ([]*domain.Appointment, int, error)
	GetWorkOrder(ctx context.Context, id string) (*domain.WorkOrder, error)
	ListWorkOrders(ctx context.Context, f WorkOrderFilter) ([]*domain.WorkOrder, int, error)
	// Cancel cancels a confirmed appointment and its work order, freeing the slot. Cancelling a
	// cancelled appointment changes nothing; a completed one is domain.ErrInvalidTransition.
	Cancel(ctx context.Context, id string) (*domain.Appointment, error)
	// Reschedule moves a confirmed appointment (whose work order is not started) to another
	// bookable slot; the slot taken meanwhile is domain.ErrSlotUnavailable.
	Reschedule(ctx context.Context, id string, r RescheduleRequest) (*domain.Appointment, error)
	// ChangeWorkOrderState moves a work order to inProgress or completed; completing it also
	// completes its appointment and records evt.workorder.completed.
	ChangeWorkOrderState(ctx context.Context, id, state string) (*domain.WorkOrder, error)
	// AssignTechnician gives the work order (and its appointment) to the technician, who must be
	// on shift in the appointment's slot and cover its place. Only an acknowledged work order is
	// reassigned (domain.ErrInvalidTransition otherwise); a technician who cannot take the slot, or
	// whose slot a booking took first, is domain.ErrSlotUnavailable; an unknown one is a
	// validation error. Repeating the current technician changes nothing and records nothing.
	AssignTechnician(ctx context.Context, workOrderID, technicianID string) (*domain.WorkOrder, error)

	// ListTechnicians, GetTechnician, CreateTechnician and UpdateTechnician are the admin
	// operations on technicians, their shifts and coverage areas. Input is validated
	// (domain.ValidationError); a taken id is domain.ErrAlreadyExists.
	ListTechnicians(ctx context.Context) ([]domain.Technician, error)
	GetTechnician(ctx context.Context, id string) (*domain.Technician, error)
	CreateTechnician(ctx context.Context, t domain.Technician) (*domain.Technician, error)
	UpdateTechnician(ctx context.Context, t domain.Technician) (*domain.Technician, error)
}

// ErasureGuard answers whether a customer was erased (docs/architecture/PERSONAL_DATA.md 4.5), for
// the writes that could recreate what the erase removed.
type ErasureGuard interface {
	// IsErased reports whether the tombstone ledger holds the customer. It takes the customer's lock
	// until the end of the transaction, so a booking that read "not erased" cannot commit after an
	// erase that already looked for the customer's appointments. It needs a transaction.
	IsErased(ctx context.Context, customerID string) (bool, error)
}

// ErasureStore holds the data operations of the erase of a customer. Every method needs a
// transaction (TransactionManager.Run): the erase is one local transaction (4.3).
type ErasureStore interface {
	ErasureGuard
	// LockCustomer takes the customer's lock for the transaction, before anything is read or written.
	LockCustomer(ctx context.Context, customerID string) error
	// LiveAppointmentIDs returns the confirmed appointments of the customer, whose visit has not
	// happened.
	LiveAppointmentIDs(ctx context.Context, customerID string) ([]string, error)
	// Anonymise scrubs the outbox rows that name the customer (4.9), removes the customer, order and
	// place links of the customer's appointments and work orders (4.6) and redacts the audit rows
	// (4.8), in that order. tombstone is the erased-<uuid> id of this run. It is idempotent.
	Anonymise(ctx context.Context, customerID, tombstone string) (domain.ErasureResult, error)
	// RecordErased writes the customer to the tombstone ledger (4.5).
	RecordErased(ctx context.Context, customerID string) error
	// QueueConfirmation stores evt.privacy.customer.erased in the outbox (4.10), without a user.
	QueueConfirmation(ctx context.Context, c erasure.Confirmation) error
}

// AppointmentCanceller cancels one appointment with its work order for an erase
// (Scheduling.CancelForErasure): like Cancel, but it records the two cancel events anonymised (no
// customer, order or place), since the ordinary events would carry the customer being erased.
type AppointmentCanceller interface {
	CancelForErasure(ctx context.Context, id string) (*domain.Appointment, error)
}

// ErasureUseCase is what the evt.customer.deleted consumer needs.
type ErasureUseCase interface {
	// EraseCustomer erases the customer and queues the confirmation, in one transaction. It is
	// idempotent: a second call changes nothing and queues the confirmation again.
	EraseCustomer(ctx context.Context, customerID string) error
}
