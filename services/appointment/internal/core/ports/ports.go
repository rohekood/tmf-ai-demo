// Package ports declares what the use case needs from the outside (storage, transactions,
// events) and what the HTTP adapter needs from the use case.
package ports

import (
	"context"
	"time"

	"tmf/services/appointment/internal/core/domain"
)

// AppointmentFilter selects and pages appointments. An empty string matches everything.
type AppointmentFilter struct {
	OrderID string
	Status  string
	Offset  int
	Limit   int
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
	ListTechnicians(ctx context.Context) ([]domain.Technician, error)
	GetTechnician(ctx context.Context, id string) (*domain.Technician, error)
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
	UpdateWorkOrder(ctx context.Context, w *domain.WorkOrder) error
	// SetAppointmentStatus changes the status of an appointment.
	SetAppointmentStatus(ctx context.Context, id, status string, at time.Time) error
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
}

// SearchRequest is a TMF646 searchTimeSlot: the zero times mean "from now" and "to the horizon".
type SearchRequest struct {
	From, To time.Time
}

// AvailableSlot is a slot with at least one free technician.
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
}

// Scheduling is the use case the HTTP adapter calls.
type Scheduling interface {
	SearchTimeSlots(ctx context.Context, r SearchRequest) ([]AvailableSlot, error)
	Book(ctx context.Context, r BookingRequest) (*domain.Appointment, *domain.WorkOrder, error)
	GetAppointment(ctx context.Context, id string) (*domain.Appointment, error)
	ListAppointments(ctx context.Context, f AppointmentFilter) ([]*domain.Appointment, int, error)
	GetWorkOrder(ctx context.Context, id string) (*domain.WorkOrder, error)
	ListWorkOrders(ctx context.Context, f WorkOrderFilter) ([]*domain.WorkOrder, int, error)
	// ChangeWorkOrderState moves a work order to inProgress or completed; completing it also
	// completes its appointment and records evt.workorder.completed.
	ChangeWorkOrderState(ctx context.Context, id, state string) (*domain.WorkOrder, error)
}
