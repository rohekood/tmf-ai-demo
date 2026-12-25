// Package usecase implements slot search, booking, cancel, reschedule and work order handling.
package usecase

import (
	"context"
	"errors"
	"fmt"
	"slices"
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
	cal    domain.Calendar
	now    func() time.Time
	newID  func() string
	// afterLock, when set, runs inside each reschedule attempt's transaction right after the work
	// order is locked. It is nil in production; tests use it to hold a transaction open.
	afterLock func(ctx context.Context, appointmentID string)
}

// Option adjusts a Scheduling; tests use them to fix the clock and the ids.
type Option func(*Scheduling)

// WithClock replaces the clock.
func WithClock(now func() time.Time) Option { return func(s *Scheduling) { s.now = now } }

// WithIDGenerator replaces the generator of appointment and work order ids (random UUIDs by default).
func WithIDGenerator(f func() string) Option { return func(s *Scheduling) { s.newID = f } }

// WithCalendar replaces the slot calendar.
func WithCalendar(c domain.Calendar) Option { return func(s *Scheduling) { s.cal = c } }

// WithAfterLockHook sets a function that runs inside every reschedule attempt, in its transaction,
// right after the work order is locked and before anything is read or written. Tests use it to hold
// one transaction open while another starts, so a race is decided by the lock and not by timing.
func WithAfterLockHook(f func(ctx context.Context, appointmentID string)) Option {
	return func(s *Scheduling) { s.afterLock = f }
}

var _ ports.Scheduling = (*Scheduling)(nil)

// New returns the use case over repo, writing through tm and recording events through events.
func New(repo ports.Repository, tm ports.TransactionManager, events ports.EventPublisher, opts ...Option) *Scheduling {
	s := &Scheduling{repo: repo, tm: tm, events: events, cal: domain.DefaultCalendar(), now: time.Now, newID: uuid.NewString}
	for _, o := range opts {
		o(s)
	}
	return s
}

// SearchTimeSlots lists the slots of the range that still have a free technician, in time order.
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
	slots := s.cal.Slots(from, to, now)
	if len(slots) == 0 {
		return []ports.AvailableSlot{}, nil
	}
	techs, err := s.repo.ListTechnicians(ctx)
	if err != nil {
		return nil, err
	}
	booked, err := s.repo.BookedSlots(ctx, slots[0].Start, slots[len(slots)-1].End)
	if err != nil {
		return nil, err
	}
	taken := map[time.Time]int{}
	for _, b := range booked {
		taken[b.Start.UTC()]++
	}
	out := []ports.AvailableSlot{}
	for _, sl := range slots {
		if free := len(techs) - taken[sl.Start]; free > 0 {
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
	candidates, err := s.candidates(ctx, r.TechnicianID)
	if err != nil {
		return nil, nil, err
	}
	for _, tech := range candidates {
		a := domain.Appointment{
			ID: s.newID(), TechnicianID: tech, Start: start, End: end, Status: domain.AppointmentConfirmed,
			CustomerID: r.CustomerID, OrderID: r.OrderID, PlaceID: r.PlaceID, CreatedAt: now, UpdatedAt: now,
		}
		w := domain.WorkOrder{
			ID: s.newID(), AppointmentID: a.ID, TechnicianID: tech, WorkType: domain.WorkTypeInstallation,
			State: domain.WorkAcknowledged, ScheduledStart: start, ScheduledEnd: end, OrderID: r.OrderID,
			CreatedAt: now, UpdatedAt: now,
		}
		err := s.tm.Run(ctx, func(ctx context.Context) error {
			if err := s.repo.CreateAppointment(ctx, &a, &w); err != nil {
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
		a.Status, a.UpdatedAt = domain.AppointmentCancelled, next.UpdatedAt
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
	candidates, err := s.candidates(ctx, r.TechnicianID)
	if err != nil {
		return nil, err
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

// candidates are the technicians to try, in id order: the requested one (which must exist) or all.
func (s *Scheduling) candidates(ctx context.Context, requested string) ([]string, error) {
	if requested != "" {
		t, err := s.repo.GetTechnician(ctx, requested)
		if errors.Is(err, domain.ErrNotFound) {
			return nil, domain.Invalid("technician %q does not exist", requested)
		}
		if err != nil {
			return nil, err
		}
		return []string{t.ID}, nil
	}
	techs, err := s.repo.ListTechnicians(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(techs))
	for i, t := range techs {
		ids[i] = t.ID
	}
	slices.Sort(ids)
	return ids, nil
}

// GetAppointment returns one appointment.
func (s *Scheduling) GetAppointment(ctx context.Context, id string) (*domain.Appointment, error) {
	return s.repo.GetAppointment(ctx, id)
}

// ListAppointments returns a page of appointments and the number of matches.
func (s *Scheduling) ListAppointments(ctx context.Context, f ports.AppointmentFilter) ([]*domain.Appointment, int, error) {
	return s.repo.ListAppointments(ctx, f)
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
