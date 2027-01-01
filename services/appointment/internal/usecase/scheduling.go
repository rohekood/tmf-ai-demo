// Package usecase implements slot search, booking, cancel, reschedule and work order handling.
//
// WithAfterLockHook and WithBeforeTechnicianLockHook are test seams: they exist so that race tests
// in other packages (the adapter tests drive this package from outside, so an export_test.go
// seam would not reach them, and a build tag would hide them from the default test run) can hold a
// transaction open at a known point. Production wiring (cmd/.../main.go) must never pass them; both
// are nil by default and the package is internal/, so nothing outside this module can.
package usecase

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"tmf/services/appointment/internal/core/domain"
	"tmf/services/appointment/internal/core/ports"
)

// Scheduling offers slots, books appointments and runs their work orders. Every write runs in one
// transaction together with its events.
type Scheduling struct {
	repo   ports.Repository
	tm     ports.TransactionManager
	events ports.EventPublisher
	wfm    ports.Workforce
	// localCrew is set when the workforce adapter keeps the crew in this service's own database
	// (the stand-in): only then may the technician admin API write it.
	localCrew bool
	// wfmTimeout bounds each Dispatch and CancelDispatch made inside a transaction.
	wfmTimeout time.Duration
	// guard answers whether a customer was erased (nil: no guard). Book checks it before it stores
	// an appointment for a customer.
	guard ports.ErasureGuard
	cal   domain.Calendar
	now   func() time.Time
	newID func() string
	// afterLock, when set, runs inside each reschedule attempt's transaction right after the work
	// order is locked. It is nil in production; tests use it to hold a transaction open.
	afterLock func(ctx context.Context, appointmentID string)
	// beforeTechLock, when set, runs inside each booking and reschedule attempt's transaction right
	// before the technician row is locked. Nil in production.
	beforeTechLock func(ctx context.Context, technicianID string)
}

// Option adjusts a Scheduling; tests use them to fix the clock and the ids.
type Option func(*Scheduling)

// WithLocalCrew says the crew lives in this service's database, so CreateTechnician and
// UpdateTechnician may write it. Without it they are domain.ErrNotSupported: a real workforce
// system owns its technicians.
func WithLocalCrew() Option { return func(s *Scheduling) { s.localCrew = true } }

// DefaultWorkforceTimeout is how long one call to the field workforce system may take inside a
// transaction (see WithWorkforceTimeout).
const DefaultWorkforceTimeout = 5 * time.Second

// WithWorkforceTimeout sets the deadline of each Dispatch and CancelDispatch made inside a
// transaction (DefaultWorkforceTimeout when unset or not positive). The transaction holds row
// locks while the call runs, so the use case bounds it whatever the adapter does; a call that runs
// out of time fails the write with domain.ErrWorkforceUnavailable (503) and the transaction
// rolls back.
func WithWorkforceTimeout(d time.Duration) Option { return func(s *Scheduling) { s.wfmTimeout = d } }

// WithErasureGuard makes Book refuse a booking for a customer whose erase has run
// (domain.ErrCustomerErased, PERSONAL_DATA.md 4.5): the booking would recreate what the erase removed.
func WithErasureGuard(g ports.ErasureGuard) Option { return func(s *Scheduling) { s.guard = g } }

// WithClock replaces the clock.
func WithClock(now func() time.Time) Option { return func(s *Scheduling) { s.now = now } }

// WithIDGenerator replaces the generator of appointment and work order ids (random UUIDs by default).
func WithIDGenerator(f func() string) Option { return func(s *Scheduling) { s.newID = f } }

// WithCalendar replaces the slot calendar.
func WithCalendar(c domain.Calendar) Option { return func(s *Scheduling) { s.cal = c } }

// WithAfterLockHook sets a function that runs inside every reschedule attempt and every technician
// assignment (with the appointment's id), in its transaction, right after the work order is locked
// and before anything is read or written. Tests use it to hold one transaction open while another
// starts, so a race is decided by the lock and not by timing.
func WithAfterLockHook(f func(ctx context.Context, appointmentID string)) Option {
	return func(s *Scheduling) { s.afterLock = f }
}

// WithBeforeTechnicianLockHook sets a function that runs inside every booking and reschedule
// attempt, in its transaction, right before the technician row is locked FOR SHARE and availability
// is re-checked (for a reschedule that is after the work order lock). Tests use it to edit the
// technician's shifts between the availability read and the insert, deterministically.
func WithBeforeTechnicianLockHook(f func(ctx context.Context, technicianID string)) Option {
	return func(s *Scheduling) { s.beforeTechLock = f }
}

// lockTechnician locks the technician row FOR SHARE and re-checks on the locked row that they can
// still take the slot for the place, as the shifts and areas may have been edited since the
// candidates were read. If not it is domain.ErrSlotUnavailable. UpdateTechnician locks the same row
// FOR UPDATE and takes no other lock a booking holds (work orders, appointments), and a booking
// takes this lock after the work order lock and before touching any appointment row, so the lock
// order is work order, then technician, then appointment: no cycle is possible.
func (s *Scheduling) lockTechnician(ctx context.Context, id string, slot domain.Slot, place domain.Place) error {
	if s.beforeTechLock != nil {
		s.beforeTechLock(ctx, id)
	}
	t, err := s.wfm.TechnicianForBooking(ctx, id)
	if err != nil {
		return err
	}
	if !t.CanTake(slot, place) {
		return fmt.Errorf("%w: technician %s is no longer on shift in that slot or no longer covers the place", domain.ErrSlotUnavailable, t.ID)
	}
	return nil
}

var (
	_ ports.Scheduling        = (*Scheduling)(nil)
	_ ports.OrderCancellation = (*Scheduling)(nil)
)

// New returns the use case over repo, writing through tm, recording events through events and
// asking the field workforce system wfm who can take a slot and handing it the work orders.
func New(repo ports.Repository, tm ports.TransactionManager, events ports.EventPublisher, wfm ports.Workforce, opts ...Option) *Scheduling {
	s := &Scheduling{repo: repo, tm: tm, events: events, wfm: wfm, cal: domain.DefaultCalendar(), now: time.Now, newID: uuid.NewString, wfmTimeout: DefaultWorkforceTimeout}
	for _, o := range opts {
		o(s)
	}
	if s.wfmTimeout <= 0 {
		s.wfmTimeout = DefaultWorkforceTimeout
	}
	return s
}

// SearchTimeSlots lists the slots of the range that still have a free technician, in time order.
// A technician is free in a slot when it lies inside one of their shifts, they cover the requested
// place (when one is named) and no live appointment of theirs starts in it.
func (s *Scheduling) SearchTimeSlots(ctx context.Context, r ports.SearchRequest) ([]ports.AvailableSlot, error) {
	now := s.now().UTC()
	from, to := r.From, r.To
	if from.IsZero() {
		from = now
	}
	if to.IsZero() {
		to = s.cal.Horizon(now)
	}
	if !to.After(from) {
		return nil, domain.Invalid("the end of the requested time slot must be after its start")
	}
	if err := r.Place.Validate(); err != nil {
		return nil, err
	}
	slots := s.cal.Slots(from, to, now)
	if len(slots) == 0 {
		return []ports.AvailableSlot{}, nil
	}
	techs, err := s.wfm.Technicians(ctx)
	if err != nil {
		return nil, err
	}
	booked, err := s.repo.BookedSlots(ctx, slots[0].Start, slots[len(slots)-1].End)
	if err != nil {
		return nil, err
	}
	taken := map[time.Time]map[string]bool{}
	for _, b := range booked {
		start := b.Start.UTC()
		if taken[start] == nil {
			taken[start] = map[string]bool{}
		}
		taken[start][b.TechnicianID] = true
	}
	out := []ports.AvailableSlot{}
	for _, sl := range slots {
		free := 0
		for _, t := range techs {
			if t.CanTake(sl, r.Place) && !taken[sl.Start][t.ID] {
				free++
			}
		}
		if free > 0 {
			out = append(out, ports.AvailableSlot{Slot: sl, Free: free})
		}
	}
	return out, nil
}

// Book creates the appointment and its work order for the slot, on the requested technician or on
// the first free one, and records evt.appointment.booked and evt.workorder.created in the same
// transaction. Two bookings of one technician and slot cannot both commit: the database's unique
// constraint refuses the second (domain.ErrSlotUnavailable), and without a requested technician
// the next free one is tried.
func (s *Scheduling) Book(ctx context.Context, r ports.BookingRequest) (*domain.Appointment, *domain.WorkOrder, error) {
	now := s.now().UTC()
	start, end := r.Start.UTC(), r.End.UTC()
	if !s.cal.Offers(start, end, now) {
		return nil, nil, domain.Invalid("validFor is not a bookable time slot: search the available ones first")
	}
	if err := r.Place.Validate(); err != nil {
		return nil, nil, err
	}
	// One form of the id in every row, so the erase by the canonical id finds it (4.13).
	r.CustomerID = domain.CanonicalCustomerID(r.CustomerID)
	candidates, err := s.candidates(ctx, domain.Slot{Start: start, End: end}, r.Place, r.TechnicianID)
	if err != nil {
		return nil, nil, err
	}
	for _, tech := range candidates {
		a := domain.Appointment{
			ID: s.newID(), TechnicianID: tech, Start: start, End: end, Status: domain.AppointmentConfirmed,
			CustomerID: r.CustomerID, OrderID: r.OrderID, PlaceID: r.PlaceID, Place: trimPlace(r.Place), CreatedAt: now, UpdatedAt: now,
		}
		w := domain.WorkOrder{
			ID: s.newID(), AppointmentID: a.ID, TechnicianID: tech, WorkType: domain.WorkTypeInstallation,
			State: domain.WorkAcknowledged, ScheduledStart: start, ScheduledEnd: end, OrderID: r.OrderID,
			CreatedAt: now, UpdatedAt: now,
		}
		err := s.tm.Run(ctx, func(ctx context.Context) error {
			if err := s.refuseErased(ctx, r.CustomerID); err != nil {
				return err
			}
			if err := s.lockTechnician(ctx, tech, domain.Slot{Start: start, End: end}, r.Place); err != nil {
				return err
			}
			if err := s.repo.CreateAppointment(ctx, &a, &w); err != nil {
				return err
			}
			if err := s.dispatch(ctx, dispatchOf(a, w)); err != nil {
				return err
			}
			if err := s.events.PublishAppointmentBooked(ctx, a); err != nil {
				return err
			}
			return s.events.PublishWorkOrderCreated(ctx, w)
		})
		if errors.Is(err, domain.ErrSlotUnavailable) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		return &a, &w, nil
	}
	return nil, nil, domain.ErrSlotUnavailable
}

// Cancel cancels the appointment and its work order and records evt.appointment.cancelled and
// evt.workorder.cancelled, all in one transaction. The slot is free at once: the partial unique
// index no longer covers the row. The work order is locked first (as completion and reschedule do),
// so a cancel racing either of them serialises behind it. Cancelling a cancelled appointment changes
// nothing and records nothing; a completed one is refused (domain.ErrInvalidTransition).
func (s *Scheduling) Cancel(ctx context.Context, id string) (*domain.Appointment, error) {
	return s.cancel(ctx, id, false)
}

// CancelForErasure is Cancel for a visit of a customer whose erase is running (EraseCustomer, phase 1):
// the same transaction, work order, slot and dispatch withdrawal, but the two cancel events are
// recorded anonymised (PublishAppointmentCancelledAnonymised, PublishWorkOrderCancelledAnonymised):
// only the ids, the technician, the slot and the new state, never the customer, order or place. The
// ordinary events carry the customer (evt.appointment.cancelled) and the order (both), and a row
// committed here would wait PENDING for the erase transaction to scrub it, where the relay could
// publish it first. The anonymised rows name nobody, so they are relayed (TMF646 notifies every state
// change of an appointment, TMF697 of a work order) and the erase's scrub leaves them
// (PERSONAL_DATA.md 3.6).
func (s *Scheduling) CancelForErasure(ctx context.Context, id string) (*domain.Appointment, error) {
	return s.cancel(ctx, id, true)
}

// cancel is Cancel; anonymised says the two cancel events are recorded without personal data.
func (s *Scheduling) cancel(ctx context.Context, id string, anonymised bool) (*domain.Appointment, error) {
	var out *domain.Appointment
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		w, err := s.repo.LockWorkOrderByAppointment(ctx, id)
		if err != nil {
			return err
		}
		a, err := s.repo.GetAppointment(ctx, id)
		if err != nil {
			return err
		}
		out = a
		next, changed, err := w.Cancel(s.now().UTC())
		if err != nil || !changed {
			return err
		}
		if err := s.repo.UpdateWorkOrder(ctx, &next); err != nil {
			return err
		}
		if err := s.repo.SetAppointmentStatus(ctx, id, domain.AppointmentCancelled, next.UpdatedAt); err != nil {
			return err
		}
		if err := s.cancelDispatch(ctx, w.ID); err != nil {
			return err
		}
		a.Status, a.UpdatedAt = domain.AppointmentCancelled, next.UpdatedAt
		if anonymised {
			if err := s.events.PublishAppointmentCancelledAnonymised(ctx, *a); err != nil {
				return err
			}
			return s.events.PublishWorkOrderCancelledAnonymised(ctx, next)
		}
		if err := s.events.PublishAppointmentCancelled(ctx, *a); err != nil {
			return err
		}
		return s.events.PublishWorkOrderCancelled(ctx, next)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// maxAppointmentsPerOrder is how many appointments of one order CancelForOrder reads. An order
// holds one live appointment (the unique index of migration 000006), so this only bounds the
// read.
const maxAppointmentsPerOrder = 100

// CancelForOrder cancels the confirmed appointments of the product order, each with Cancel (own
// transaction, work order, dispatch withdrawal and both events), after the order itself was
// cancelled. It is idempotent: a redelivery finds nothing confirmed and changes nothing, and an
// appointment that completed meanwhile is left as it is (the installation happened). Any other
// failure is returned, so the caller retries: the appointments cancelled before it stay cancelled.
func (s *Scheduling) CancelForOrder(ctx context.Context, orderID string) error {
	if strings.TrimSpace(orderID) == "" {
		return domain.Invalid("orderId is required")
	}
	live, _, err := s.repo.ListAppointments(ctx, ports.AppointmentFilter{
		OrderID: orderID, Status: domain.AppointmentConfirmed, Limit: maxAppointmentsPerOrder,
	})
	if err != nil {
		return err
	}
	for _, a := range live {
		if _, err := s.Cancel(ctx, a.ID); errors.Is(err, domain.ErrInvalidTransition) {
			slog.WarnContext(ctx, "appointment of a cancelled product order is completed and stays", "orderId", orderID, "appointmentId", a.ID)
		} else if err != nil {
			return err
		}
	}
	return nil
}

// Reschedule moves the appointment and its work order to another bookable slot, on the requested
// technician or else the current one if free, then the others in id order, and records
// evt.appointment.rescheduled and evt.workorder.rescheduled in the same transaction. It is the same
// race as a booking and is decided the same way: the unique index refuses a move into a slot that a
// booking (or another move) took first, each attempt in its own transaction. Only an appointment
// whose work order is not started moves; a move to the slot it holds changes nothing.
func (s *Scheduling) Reschedule(ctx context.Context, id string, r ports.RescheduleRequest) (*domain.Appointment, error) {
	now := s.now().UTC()
	start, end := r.Start.UTC(), r.End.UTC()
	if !s.cal.Offers(start, end, now) {
		return nil, domain.Invalid("validFor is not a bookable time slot: search the available ones first")
	}
	current, err := s.repo.GetAppointment(ctx, id)
	if err != nil {
		return nil, err
	}
	// A cancelled or completed appointment never moves: refuse it once here instead of opening a
	// transaction for it. The work order state checked under the lock stays authoritative.
	if current.Status == domain.AppointmentCancelled || current.Status == domain.AppointmentCompleted {
		return nil, fmt.Errorf("%w: a %s appointment cannot be rescheduled", domain.ErrInvalidTransition, current.Status)
	}
	// The technician must be on shift and cover the place the appointment was booked for.
	candidates, err := s.candidates(ctx, domain.Slot{Start: start, End: end}, current.Place, r.TechnicianID)
	if err != nil {
		return nil, err
	}
	// The current technician goes first when no one was asked for: the visit stays with them.
	if r.TechnicianID == "" {
		slices.SortStableFunc(candidates, func(x, y string) int { return b2i(y == current.TechnicianID) - b2i(x == current.TechnicianID) })
	}
	for _, tech := range candidates {
		out, err := s.moveTo(ctx, id, tech, start, end)
		if errors.Is(err, domain.ErrSlotUnavailable) {
			continue
		}
		return out, err
	}
	return nil, domain.ErrSlotUnavailable
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// moveTo is one reschedule attempt, in one transaction.
func (s *Scheduling) moveTo(ctx context.Context, id, tech string, start, end time.Time) (*domain.Appointment, error) {
	var out *domain.Appointment
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		w, err := s.repo.LockWorkOrderByAppointment(ctx, id)
		if err != nil {
			return err
		}
		if s.afterLock != nil {
			s.afterLock(ctx, id)
		}
		a, err := s.repo.GetAppointment(ctx, id)
		if err != nil {
			return err
		}
		out = a
		if a.TechnicianID == tech && a.Start.Equal(start) && a.End.Equal(end) && a.Status == domain.AppointmentConfirmed {
			return nil
		}
		if err := s.lockTechnician(ctx, tech, domain.Slot{Start: start, End: end}, a.Place); err != nil {
			return err
		}
		now := s.now().UTC()
		next, err := w.Reschedule(tech, start, end, now)
		if err != nil {
			return err
		}
		if err := s.repo.MoveAppointment(ctx, id, tech, start, end, now); err != nil {
			return err
		}
		if err := s.repo.UpdateWorkOrder(ctx, &next); err != nil {
			return err
		}
		previous := *a
		a.TechnicianID, a.Start, a.End, a.UpdatedAt = tech, start, end, now
		if err := s.dispatch(ctx, dispatchOf(*a, next)); err != nil {
			return err
		}
		if err := s.events.PublishAppointmentRescheduled(ctx, *a, previous); err != nil {
			return err
		}
		return s.events.PublishWorkOrderRescheduled(ctx, next)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// AssignTechnician gives the work order, and with it its appointment, to another technician, the
// slot unchanged, and records evt.workorder.assigned and evt.appointment.reassigned in the same
// transaction. The work order is locked first (as cancel, reschedule and completion do, so they
// serialise with it), then the technician row FOR SHARE with CanTake re-checked on the locked row
// (the appointment's stored place; none means only a technician covering "*"), then the
// appointment row is moved: the partial unique index (technician_id, slot_start) decides a race with
// a booking or a reschedule into the same technician and slot (domain.ErrSlotUnavailable). Only an
// acknowledged work order is reassigned. Giving it to its current technician changes nothing and
// records nothing, whatever its state.
func (s *Scheduling) AssignTechnician(ctx context.Context, workOrderID, technicianID string) (*domain.WorkOrder, error) {
	if technicianID == "" {
		return nil, domain.Invalid("a technician id is required")
	}
	_, err := s.wfm.Technician(ctx, technicianID)
	if errors.Is(err, domain.ErrNotFound) {
		return nil, domain.Invalid("technician %q does not exist", technicianID)
	}
	if err != nil {
		return nil, err
	}
	var out *domain.WorkOrder
	err = s.tm.Run(ctx, func(ctx context.Context) error {
		w, err := s.repo.LockWorkOrder(ctx, workOrderID)
		if err != nil {
			return err
		}
		out = w
		if s.afterLock != nil {
			s.afterLock(ctx, w.AppointmentID)
		}
		if w.TechnicianID == technicianID {
			return nil
		}
		a, err := s.repo.GetAppointment(ctx, w.AppointmentID)
		if err != nil {
			return err
		}
		now := s.now().UTC()
		next, err := w.Assign(technicianID, now)
		if err != nil {
			return err
		}
		if err := s.lockTechnician(ctx, technicianID, domain.Slot{Start: a.Start, End: a.End}, a.Place); err != nil {
			return err
		}
		if err := s.repo.MoveAppointment(ctx, a.ID, technicianID, a.Start, a.End, now); err != nil {
			return err
		}
		if err := s.repo.UpdateWorkOrder(ctx, &next); err != nil {
			return err
		}
		previous := *a
		a.TechnicianID, a.UpdatedAt = technicianID, now
		out = &next
		if err := s.dispatch(ctx, dispatchOf(*a, next)); err != nil {
			return err
		}
		if err := s.events.PublishWorkOrderAssigned(ctx, next, previous.TechnicianID); err != nil {
			return err
		}
		return s.events.PublishAppointmentReassigned(ctx, *a, previous)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// dispatch sends the work order to the field workforce system within the deadline.
func (s *Scheduling) dispatch(ctx context.Context, d ports.DispatchRequest) error {
	return s.boundedWFM(ctx, func(ctx context.Context) error { return s.wfm.Dispatch(ctx, d) })
}

// cancelDispatch withdraws the work order from the field workforce system within the deadline.
func (s *Scheduling) cancelDispatch(ctx context.Context, workOrderID string) error {
	return s.boundedWFM(ctx, func(ctx context.Context) error { return s.wfm.CancelDispatch(ctx, workOrderID) })
}

// boundedWFM runs one call to the workforce system with the deadline of wfmTimeout. The transaction
// holds row locks meanwhile, so a call that is not done in time is cut off and fails as
// domain.ErrWorkforceUnavailable (503), whatever error the adapter returned for its cancelled
// context. A deadline of the caller's own context is not rewritten.
func (s *Scheduling) boundedWFM(ctx context.Context, call func(context.Context) error) error {
	wctx, cancel := context.WithTimeout(ctx, s.wfmTimeout)
	defer cancel()
	err := call(wctx)
	if err != nil && ctx.Err() == nil && wctx.Err() != nil &&
		!errors.Is(err, domain.ErrWorkforceUnavailable) && !errors.Is(err, domain.ErrSlotUnavailable) {
		return fmt.Errorf("%w: no answer within %s: %v", domain.ErrWorkforceUnavailable, s.wfmTimeout, err)
	}
	return err
}

// candidates are the technicians to try for the slot, in id order: those with a shift covering it
// and covering the place, or the requested one. The requested technician must exist (else a
// validation error); if they cannot take the slot the booking is refused as unavailable (409). When
// nobody can take the slot at all it is not an offered slot (validation error), as search would
// not have listed it.
func (s *Scheduling) candidates(ctx context.Context, slot domain.Slot, place domain.Place, requested string) ([]string, error) {
	if requested != "" {
		t, err := s.wfm.Technician(ctx, requested)
		if errors.Is(err, domain.ErrNotFound) {
			return nil, domain.Invalid("technician %q does not exist", requested)
		}
		if err != nil {
			return nil, err
		}
		if !t.CanTake(slot, place) {
			return nil, fmt.Errorf("%w: technician %s is not on shift in that slot or does not cover the place", domain.ErrSlotUnavailable, t.ID)
		}
		return []string{t.ID}, nil
	}
	techs, err := s.wfm.Technicians(ctx)
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for _, t := range techs {
		if t.CanTake(slot, place) {
			ids = append(ids, t.ID)
		}
	}
	if len(ids) == 0 {
		return nil, domain.Invalid("validFor is not a bookable time slot: no technician is on shift there and covers the place")
	}
	slices.Sort(ids)
	return ids, nil
}

// dispatchOf is the work order as the workforce system receives it.
func dispatchOf(a domain.Appointment, w domain.WorkOrder) ports.DispatchRequest {
	return ports.DispatchRequest{
		WorkOrderID: w.ID, AppointmentID: a.ID, TechnicianID: w.TechnicianID, WorkType: w.WorkType,
		Start: w.ScheduledStart.UTC(), End: w.ScheduledEnd.UTC(), CustomerID: a.CustomerID, OrderID: w.OrderID,
		PlaceID: a.PlaceID, Place: a.Place, UpdatedAt: w.UpdatedAt.UTC(),
	}
}

// trimPlace removes the white space around the city and postcode of a place.
func trimPlace(p domain.Place) domain.Place {
	return domain.Place{City: strings.TrimSpace(p.City), Postcode: strings.TrimSpace(p.Postcode)}
}

// ListTechnicians returns the technicians with their shifts and coverage areas.
func (s *Scheduling) ListTechnicians(ctx context.Context) ([]domain.Technician, error) {
	return s.wfm.Technicians(ctx)
}

// GetTechnician returns one technician.
func (s *Scheduling) GetTechnician(ctx context.Context, id string) (*domain.Technician, error) {
	return s.wfm.Technician(ctx, id)
}

// CreateTechnician validates and stores a new technician with their shifts and coverage areas.
// The id is the client's; one already in use is domain.ErrAlreadyExists.
func (s *Scheduling) CreateTechnician(ctx context.Context, t domain.Technician) (*domain.Technician, error) {
	if !s.localCrew {
		return nil, domain.ErrNotSupported
	}
	t, err := t.Validated()
	if err != nil {
		return nil, err
	}
	if err := s.tm.Run(ctx, func(ctx context.Context) error { return s.repo.CreateTechnician(ctx, &t) }); err != nil {
		return nil, err
	}
	return &t, nil
}

// UpdateTechnician replaces the name, shifts and coverage areas of a technician. Appointments
// already booked keep their technician even if the new shifts no longer cover them; only later
// searches, bookings and reschedules see the change.
func (s *Scheduling) UpdateTechnician(ctx context.Context, t domain.Technician) (*domain.Technician, error) {
	if !s.localCrew {
		return nil, domain.ErrNotSupported
	}
	t, err := t.Validated()
	if err != nil {
		return nil, err
	}
	if err := s.tm.Run(ctx, func(ctx context.Context) error { return s.repo.UpdateTechnician(ctx, &t) }); err != nil {
		return nil, err
	}
	return &t, nil
}

// GetAppointment returns one appointment.
func (s *Scheduling) GetAppointment(ctx context.Context, id string) (*domain.Appointment, error) {
	return s.repo.GetAppointment(ctx, id)
}

// ListAppointments returns a page of appointments and the number of matches.
func (s *Scheduling) ListAppointments(ctx context.Context, f ports.AppointmentFilter) ([]*domain.Appointment, int, error) {
	f.CustomerID = domain.CanonicalCustomerID(f.CustomerID)
	return s.repo.ListAppointments(ctx, f)
}

// refuseErased is domain.ErrCustomerErased when the customer was erased (a booking without a
// customer has nothing to check). It holds the customer's lock until the transaction ends.
func (s *Scheduling) refuseErased(ctx context.Context, customerID string) error {
	if s.guard == nil || customerID == "" {
		return nil
	}
	erased, err := s.guard.IsErased(ctx, customerID)
	if err != nil {
		return err
	}
	if erased {
		return domain.ErrCustomerErased
	}
	return nil
}

// GetWorkOrder returns one work order.
func (s *Scheduling) GetWorkOrder(ctx context.Context, id string) (*domain.WorkOrder, error) {
	return s.repo.GetWorkOrder(ctx, id)
}

// ListWorkOrders returns a page of work orders and the number of matches.
func (s *Scheduling) ListWorkOrders(ctx context.Context, f ports.WorkOrderFilter) ([]*domain.WorkOrder, int, error) {
	return s.repo.ListWorkOrders(ctx, f)
}

// ChangeWorkOrderState moves the work order to inProgress or completed. The row is locked for the
// transaction, so concurrent completions of one work order serialise: the first completes it and
// records evt.workorder.completed, the others find it completed and change nothing.
func (s *Scheduling) ChangeWorkOrderState(ctx context.Context, id, state string) (*domain.WorkOrder, error) {
	var out *domain.WorkOrder
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		w, err := s.repo.LockWorkOrder(ctx, id)
		if err != nil {
			return err
		}
		next, changed, err := w.Transition(state, s.now().UTC())
		if err != nil {
			return err
		}
		out = &next
		if !changed {
			return nil
		}
		if err := s.repo.UpdateWorkOrder(ctx, &next); err != nil {
			return err
		}
		if state != domain.WorkCompleted {
			return nil
		}
		if err := s.repo.SetAppointmentStatus(ctx, next.AppointmentID, domain.AppointmentCompleted, next.UpdatedAt); err != nil {
			return err
		}
		return s.events.PublishWorkOrderCompleted(ctx, next)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
