package usecase_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/appointment/internal/adapter/workforce/standin"
	"tmf/services/appointment/internal/core/domain"
	"tmf/services/appointment/internal/core/ports"
	"tmf/services/appointment/internal/usecase"
)

var (
	now     = time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC) // a Monday
	tue10   = time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	errBoom = errors.New("errBoom")
)

// fakeRepo is an in-memory repository whose methods fail on demand.
type fakeRepo struct {
	techs   []domain.Technician
	booked  []domain.BookedSlot
	created []domain.Appointment
	works   map[string]domain.WorkOrder
	apps    map[string]domain.Appointment
	gets    int
	moves   []string
	// moveErrs are returned by successive MoveAppointment calls (nil entries succeed).
	moveErrs []error
	statuses map[string]string
	// createErrs are returned by successive CreateAppointment calls (nil entries succeed).
	createErrs []error
	fail       map[string]error
	filterSeen any
	saved      []domain.Technician
	locks      []string
	wfm        *fakeWFM
}

// fakeWFM is the stand-in workforce system over the fake crew, which can fail on demand and
// records the order of the calls it gets.
type fakeWFM struct {
	*standin.StandIn
	fail  map[string]error
	calls []string
	// failTech fails the dispatches to one technician.
	failTech map[string]error
}

func (f *fakeWFM) Dispatch(ctx context.Context, d ports.DispatchRequest) error {
	f.calls = append(f.calls, "dispatch:"+d.WorkOrderID)
	if err := f.fail["Dispatch"]; err != nil {
		return err
	}
	if err := f.failTech[d.TechnicianID]; err != nil {
		return err
	}
	return f.StandIn.Dispatch(ctx, d)
}

func (f *fakeWFM) CancelDispatch(ctx context.Context, id string) error {
	f.calls = append(f.calls, "cancel:"+id)
	if err := f.fail["CancelDispatch"]; err != nil {
		return err
	}
	return f.StandIn.CancelDispatch(ctx, id)
}

// crew is a technician working Monday to Friday 08:00-16:00 UTC everywhere, like the seeded ones.
func crew(id string) domain.Technician {
	return domain.Technician{ID: id, Shifts: domain.WorkWeek(8, 16), Areas: []string{domain.AnyArea}}
}

func newRepo() *fakeRepo {
	r := &fakeRepo{
		techs: []domain.Technician{crew("TECH-002"), crew("TECH-001")},
		works: map[string]domain.WorkOrder{}, apps: map[string]domain.Appointment{}, statuses: map[string]string{}, fail: map[string]error{},
	}
	r.wfm = &fakeWFM{StandIn: standin.New(r), fail: map[string]error{}, failTech: map[string]error{}}
	return r
}

func (r *fakeRepo) ListTechnicians(context.Context) ([]domain.Technician, error) {
	return r.techs, r.fail["ListTechnicians"]
}

func (r *fakeRepo) GetTechnician(_ context.Context, id string) (*domain.Technician, error) {
	if err := r.fail["GetTechnician"]; err != nil {
		return nil, err
	}
	for _, t := range r.techs {
		if t.ID == id {
			return &t, nil
		}
	}
	return nil, domain.ErrNotFound
}

func (r *fakeRepo) LockTechnicianShared(ctx context.Context, id string) (*domain.Technician, error) {
	r.locks = append(r.locks, id)
	if err := r.fail["LockTechnicianShared"]; err != nil {
		return nil, err
	}
	return r.GetTechnician(ctx, id)
}

func (r *fakeRepo) BookedSlots(context.Context, time.Time, time.Time) ([]domain.BookedSlot, error) {
	return r.booked, r.fail["BookedSlots"]
}

func (r *fakeRepo) CreateAppointment(_ context.Context, a *domain.Appointment, w *domain.WorkOrder) error {
	var err error
	if len(r.createErrs) > 0 {
		err, r.createErrs = r.createErrs[0], r.createErrs[1:]
	}
	if err != nil {
		return err
	}
	a.WorkOrderID = w.ID
	r.created = append(r.created, *a)
	r.apps[a.ID] = *a
	r.works[w.ID] = *w
	return nil
}

func (r *fakeRepo) GetAppointment(_ context.Context, id string) (*domain.Appointment, error) {
	r.gets++
	if err := r.fail["GetAppointment"]; err != nil {
		return nil, err
	}
	if err := r.fail[fmt.Sprintf("GetAppointment#%d", r.gets)]; err != nil {
		return nil, err
	}
	if a, ok := r.apps[id]; ok {
		return &a, nil
	}
	return &domain.Appointment{ID: id}, nil
}

func (r *fakeRepo) LockWorkOrderByAppointment(_ context.Context, id string) (*domain.WorkOrder, error) {
	if err := r.fail["LockWorkOrderByAppointment"]; err != nil {
		return nil, err
	}
	for _, w := range r.works {
		if w.AppointmentID == id {
			return &w, nil
		}
	}
	return nil, domain.ErrNotFound
}

func (r *fakeRepo) MoveAppointment(_ context.Context, id, tech string, start, end, at time.Time) error {
	var err error
	if len(r.moveErrs) > 0 {
		err, r.moveErrs = r.moveErrs[0], r.moveErrs[1:]
	}
	if err == nil {
		err = r.fail["MoveAppointment"]
	}
	if err != nil {
		return err
	}
	r.moves = append(r.moves, tech)
	a := r.apps[id]
	a.TechnicianID, a.Start, a.End, a.UpdatedAt = tech, start, end, at
	r.apps[id] = a
	return nil
}

func (r *fakeRepo) ListAppointments(_ context.Context, f ports.AppointmentFilter) ([]*domain.Appointment, int, error) {
	r.filterSeen = f
	if f.Status != "" {
		// A status filter reads the stored appointments (the status the use case last set wins).
		var out []*domain.Appointment
		for _, a := range r.apps {
			if s, ok := r.statuses[a.ID]; ok {
				a.Status = s
			}
			if a.OrderID == f.OrderID && a.Status == f.Status {
				out = append(out, &a)
			}
		}
		return out, len(out), r.fail["ListAppointments"]
	}
	return []*domain.Appointment{{ID: "a"}}, 7, r.fail["ListAppointments"]
}

func (r *fakeRepo) GetWorkOrder(_ context.Context, id string) (*domain.WorkOrder, error) {
	return &domain.WorkOrder{ID: id}, r.fail["GetWorkOrder"]
}

func (r *fakeRepo) LockWorkOrder(_ context.Context, id string) (*domain.WorkOrder, error) {
	if err := r.fail["LockWorkOrder"]; err != nil {
		return nil, err
	}
	w, ok := r.works[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	return &w, nil
}

func (r *fakeRepo) ListWorkOrders(_ context.Context, f ports.WorkOrderFilter) ([]*domain.WorkOrder, int, error) {
	r.filterSeen = f
	return []*domain.WorkOrder{{ID: "w"}}, 3, r.fail["ListWorkOrders"]
}

func (r *fakeRepo) UpdateWorkOrder(_ context.Context, w *domain.WorkOrder) error {
	if err := r.fail["UpdateWorkOrder"]; err != nil {
		return err
	}
	r.works[w.ID] = *w
	return nil
}

func (r *fakeRepo) SetAppointmentStatus(_ context.Context, id, status string, _ time.Time) error {
	if err := r.fail["SetAppointmentStatus"]; err != nil {
		return err
	}
	r.statuses[id] = status
	if a, ok := r.apps[id]; ok {
		a.Status = status
		r.apps[id] = a
	}
	return nil
}

type fakeTM struct{ runs int }

func (m *fakeTM) Run(ctx context.Context, fn func(context.Context) error) error {
	m.runs++
	return fn(ctx)
}

type fakeEvents struct {
	moved [][2]domain.Appointment
	// assigned is (new, previous) technician per evt.workorder.assigned; reassigned the appointments.
	assigned   [][2]string
	reassigned [][2]domain.Appointment
	anonymised []domain.Appointment
	log        []string
	fail       map[string]error
}

func (e *fakeEvents) record(name string) error {
	if err := e.fail[name]; err != nil {
		return err
	}
	e.log = append(e.log, name)
	return nil
}

func (e *fakeEvents) PublishAppointmentBooked(context.Context, domain.Appointment) error {
	return e.record("booked")
}

func (e *fakeEvents) PublishWorkOrderCreated(context.Context, domain.WorkOrder) error {
	return e.record("created")
}

func (e *fakeEvents) PublishWorkOrderCompleted(context.Context, domain.WorkOrder) error {
	return e.record("completed")
}

func (e *fakeEvents) PublishAppointmentCancelled(context.Context, domain.Appointment) error {
	return e.record("appointment-cancelled")
}

func (e *fakeEvents) PublishAppointmentCancelledAnonymised(_ context.Context, a domain.Appointment) error {
	e.anonymised = append(e.anonymised, a)
	return e.record("appointment-cancelled-anonymised")
}

func (e *fakeEvents) PublishWorkOrderCancelledAnonymised(context.Context, domain.WorkOrder) error {
	return e.record("workorder-cancelled-anonymised")
}

func (e *fakeEvents) PublishAppointmentRescheduled(_ context.Context, a, previous domain.Appointment) error {
	e.moved = append(e.moved, [2]domain.Appointment{a, previous})
	return e.record("appointment-rescheduled")
}

func (e *fakeEvents) PublishWorkOrderCancelled(context.Context, domain.WorkOrder) error {
	return e.record("workorder-cancelled")
}

func (e *fakeEvents) PublishWorkOrderRescheduled(context.Context, domain.WorkOrder) error {
	return e.record("workorder-rescheduled")
}

func (e *fakeEvents) PublishWorkOrderAssigned(_ context.Context, w domain.WorkOrder, previousTechnicianID string) error {
	e.assigned = append(e.assigned, [2]string{w.TechnicianID, previousTechnicianID})
	return e.record("workorder-assigned")
}

func (e *fakeEvents) PublishAppointmentReassigned(_ context.Context, a, previous domain.Appointment) error {
	e.reassigned = append(e.reassigned, [2]domain.Appointment{a, previous})
	return e.record("appointment-reassigned")
}

func setup() (*usecase.Scheduling, *fakeRepo, *fakeEvents, *fakeTM) {
	repo, ev, tm := newRepo(), &fakeEvents{fail: map[string]error{}}, &fakeTM{}
	n := 0
	uc := usecase.New(repo, tm, ev, repo.wfm,
		usecase.WithClock(func() time.Time { return now }),
		usecase.WithIDGenerator(func() string { n++; return fmt.Sprintf("id-%d", n) }),
		usecase.WithCalendar(domain.DefaultCalendar()), usecase.WithLocalCrew())
	return uc, repo, ev, tm
}

func TestSearchTimeSlots(t *testing.T) {
	uc, repo, _, _ := setup()
	ctx := context.Background()

	got, err := uc.SearchTimeSlots(ctx, ports.SearchRequest{From: now, To: now.AddDate(0, 0, 2)})
	require.NoError(t, err)
	// Mon 10-12, 12-14, 14-16; Tue 4 slots; Wed 08-10 ends 10:00 > Wed 09:00 so not in range.
	assert.Len(t, got, 7)
	assert.Equal(t, 2, got[0].Free)

	repo.booked = []domain.BookedSlot{
		{Start: got[0].Start, TechnicianID: "TECH-001"},
		{Start: got[1].Start, TechnicianID: "TECH-001"},
		{Start: got[1].Start, TechnicianID: "TECH-002"},
	}
	after, err := uc.SearchTimeSlots(ctx, ports.SearchRequest{From: now, To: now.AddDate(0, 0, 2)})
	require.NoError(t, err)
	require.Len(t, after, 6, "a slot every technician holds is not offered")
	assert.Equal(t, 1, after[0].Free)
	assert.Equal(t, got[0].Start, after[0].Start)
	assert.Equal(t, got[2].Start, after[1].Start)

	def, err := uc.SearchTimeSlots(ctx, ports.SearchRequest{})
	require.NoError(t, err)
	assert.NotEmpty(t, def, "no range: from now to the horizon")
}

func TestSearchTimeSlots_Edges(t *testing.T) {
	uc, repo, _, _ := setup()
	ctx := context.Background()

	_, err := uc.SearchTimeSlots(ctx, ports.SearchRequest{From: now, To: now})
	assert.True(t, domain.IsValidation(err))

	empty, err := uc.SearchTimeSlots(ctx, ports.SearchRequest{From: now.AddDate(0, 0, 5), To: now.AddDate(0, 0, 6)})
	require.NoError(t, err)
	assert.NotNil(t, empty)
	assert.Empty(t, empty, "a weekend: an empty list, not an error")

	repo.fail["ListTechnicians"] = errBoom
	_, err = uc.SearchTimeSlots(ctx, ports.SearchRequest{})
	assert.ErrorIs(t, err, errBoom)
	delete(repo.fail, "ListTechnicians")

	repo.fail["BookedSlots"] = errBoom
	_, err = uc.SearchTimeSlots(ctx, ports.SearchRequest{})
	assert.ErrorIs(t, err, errBoom)
}

func TestBook(t *testing.T) {
	uc, repo, ev, _ := setup()
	req := ports.BookingRequest{Start: tue10, End: tue10.Add(2 * time.Hour), CustomerID: "c1", OrderID: "o1", PlaceID: "p1"}

	a, w, err := uc.Book(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, "TECH-001", a.TechnicianID, "no technician requested: the first free one in id order")
	assert.Equal(t, domain.AppointmentConfirmed, a.Status)
	assert.Equal(t, w.ID, a.WorkOrderID)
	assert.Equal(t, a.ID, w.AppointmentID)
	assert.Equal(t, domain.WorkAcknowledged, w.State)
	assert.Equal(t, domain.WorkTypeInstallation, w.WorkType)
	assert.Equal(t, "o1", w.OrderID)
	assert.Equal(t, []string{"booked", "created"}, ev.log)
	assert.Len(t, repo.created, 1)
}

func TestBook_RequestedTechnician(t *testing.T) {
	uc, _, _, _ := setup()
	req := ports.BookingRequest{Start: tue10, End: tue10.Add(2 * time.Hour), TechnicianID: "TECH-002"}
	a, _, err := uc.Book(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, "TECH-002", a.TechnicianID)
}

func TestBook_TriesTheNextTechnicianWhenOneIsTaken(t *testing.T) {
	uc, repo, ev, tm := setup()
	repo.createErrs = []error{domain.ErrSlotUnavailable}
	a, _, err := uc.Book(context.Background(), ports.BookingRequest{Start: tue10, End: tue10.Add(2 * time.Hour)})
	require.NoError(t, err)
	assert.Equal(t, "TECH-002", a.TechnicianID)
	assert.Equal(t, 2, tm.runs)
	assert.Equal(t, []string{"booked", "created"}, ev.log)
}

// The order already has its appointment: another technician would not help, so the booking stops
// at the first refusal instead of trying the next one.
func TestBook_AnOrderThatAlreadyHasAnAppointmentIsNotRetried(t *testing.T) {
	uc, repo, ev, tm := setup()
	repo.createErrs = []error{domain.ErrOrderAlreadyBooked}
	_, _, err := uc.Book(context.Background(), ports.BookingRequest{Start: tue10, End: tue10.Add(2 * time.Hour), OrderID: "o"})
	assert.ErrorIs(t, err, domain.ErrOrderAlreadyBooked)
	assert.Equal(t, 1, tm.runs)
	assert.Empty(t, ev.log)
}

func TestBook_Refusals(t *testing.T) {
	ctx := context.Background()
	slot := ports.BookingRequest{Start: tue10, End: tue10.Add(2 * time.Hour)}

	t.Run("not a slot of the calendar", func(t *testing.T) {
		uc, repo, _, _ := setup()
		_, _, err := uc.Book(ctx, ports.BookingRequest{Start: tue10.Add(time.Minute), End: tue10.Add(2 * time.Hour)})
		assert.True(t, domain.IsValidation(err))
		assert.Empty(t, repo.created)
	})
	t.Run("every technician is taken", func(t *testing.T) {
		uc, repo, ev, _ := setup()
		repo.createErrs = []error{domain.ErrSlotUnavailable, domain.ErrSlotUnavailable}
		_, _, err := uc.Book(ctx, slot)
		assert.ErrorIs(t, err, domain.ErrSlotUnavailable)
		assert.Empty(t, ev.log)
	})
	t.Run("the requested technician is taken", func(t *testing.T) {
		uc, repo, _, _ := setup()
		repo.createErrs = []error{domain.ErrSlotUnavailable}
		slot := slot
		slot.TechnicianID = "TECH-001"
		_, _, err := uc.Book(ctx, slot)
		assert.ErrorIs(t, err, domain.ErrSlotUnavailable, "no fallback to another technician when one was asked for")
	})
	t.Run("unknown technician", func(t *testing.T) {
		uc, _, _, _ := setup()
		slot := slot
		slot.TechnicianID = "nobody"
		_, _, err := uc.Book(ctx, slot)
		assert.True(t, domain.IsValidation(err))
	})
	t.Run("technician lookup fails", func(t *testing.T) {
		uc, repo, _, _ := setup()
		repo.fail["GetTechnician"] = errBoom
		slot := slot
		slot.TechnicianID = "TECH-001"
		_, _, err := uc.Book(ctx, slot)
		assert.ErrorIs(t, err, errBoom)
	})
	t.Run("technician list fails", func(t *testing.T) {
		uc, repo, _, _ := setup()
		repo.fail["ListTechnicians"] = errBoom
		_, _, err := uc.Book(ctx, slot)
		assert.ErrorIs(t, err, errBoom)
	})
	t.Run("the insert fails", func(t *testing.T) {
		uc, repo, _, _ := setup()
		repo.createErrs = []error{errBoom}
		_, _, err := uc.Book(ctx, slot)
		assert.ErrorIs(t, err, errBoom)
	})
	t.Run("an event cannot be recorded", func(t *testing.T) {
		for _, name := range []string{"booked", "created"} {
			uc, _, ev, _ := setup()
			ev.fail[name] = errBoom
			_, _, err := uc.Book(ctx, slot)
			assert.ErrorIs(t, err, errBoom, name)
		}
	})
}

func TestReads(t *testing.T) {
	uc, repo, _, _ := setup()
	ctx := context.Background()

	a, err := uc.GetAppointment(ctx, "x")
	require.NoError(t, err)
	assert.Equal(t, "x", a.ID)
	as, n, err := uc.ListAppointments(ctx, ports.AppointmentFilter{OrderID: "o"})
	require.NoError(t, err)
	assert.Equal(t, 7, n)
	assert.Len(t, as, 1)
	assert.Equal(t, ports.AppointmentFilter{OrderID: "o"}, repo.filterSeen)
	w, err := uc.GetWorkOrder(ctx, "y")
	require.NoError(t, err)
	assert.Equal(t, "y", w.ID)
	ws, n, err := uc.ListWorkOrders(ctx, ports.WorkOrderFilter{State: "completed"})
	require.NoError(t, err)
	assert.Equal(t, 3, n)
	assert.Len(t, ws, 1)
}

func booked(t *testing.T) (*usecase.Scheduling, *fakeRepo, *fakeEvents, *domain.Appointment, *domain.WorkOrder) {
	t.Helper()
	uc, repo, ev, _ := setup()
	a, w, err := uc.Book(context.Background(), ports.BookingRequest{Start: tue10, End: tue10.Add(2 * time.Hour), OrderID: "o"})
	require.NoError(t, err)
	ev.log = nil
	return uc, repo, ev, a, w
}

func TestChangeWorkOrderState(t *testing.T) {
	ctx := context.Background()
	uc, repo, ev, a, w := booked(t)

	_, err := uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkCompleted)
	assert.ErrorIs(t, err, domain.ErrInvalidTransition, "acknowledged cannot complete")
	assert.Empty(t, ev.log)
	assert.Empty(t, repo.statuses)

	_, err = uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkInProgress)
	assert.ErrorIs(t, err, domain.ErrInvalidTransition, "a visit cannot start before its slot")
	assert.Contains(t, err.Error(), "before its slot starts")
	assert.Equal(t, domain.WorkAcknowledged, repo.works[w.ID].State)

	clockAt(t, tue10.Add(-time.Nanosecond))
	_, err = uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkInProgress)
	assert.ErrorIs(t, err, domain.ErrInvalidTransition, "not even a nanosecond early")
	slotStarted(t)

	prog, err := uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkInProgress)
	require.NoError(t, err)
	assert.Equal(t, domain.WorkInProgress, prog.State)
	assert.Empty(t, ev.log, "starting the job is not an event of the slice")
	assert.Empty(t, repo.statuses)

	done, err := uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkCompleted)
	require.NoError(t, err)
	assert.Equal(t, domain.WorkCompleted, done.State)
	require.NotNil(t, done.CompletedAt)
	assert.Equal(t, []string{"completed"}, ev.log)
	assert.Equal(t, domain.AppointmentCompleted, repo.statuses[a.ID])

	again, err := uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkCompleted)
	require.NoError(t, err)
	assert.Equal(t, domain.WorkCompleted, again.State)
	assert.Equal(t, []string{"completed"}, ev.log, "a repeat records no second event")

	_, err = uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkInProgress)
	assert.ErrorIs(t, err, domain.ErrInvalidTransition)
}

// An order that is already inProgress with its slot still ahead (the clock went back, or it was
// started before the rule existed) cannot complete until the slot starts.
func TestChangeWorkOrderState_InProgressWithAFutureSlotCannotComplete(t *testing.T) {
	ctx := context.Background()
	uc, repo, ev, a, w := booked(t)
	start(t, uc, w.ID)

	clockAt(t, tue10.Add(-time.Hour))
	_, err := uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkCompleted)
	require.ErrorIs(t, err, domain.ErrInvalidTransition)
	assert.Contains(t, err.Error(), "cannot be completed before its slot starts")
	assert.Equal(t, domain.WorkInProgress, repo.works[w.ID].State)
	assert.Empty(t, ev.log)
	assert.Empty(t, repo.statuses)

	slotStarted(t)
	done, err := uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkCompleted)
	require.NoError(t, err)
	assert.Equal(t, domain.WorkCompleted, done.State)
	assert.Equal(t, domain.AppointmentCompleted, repo.statuses[a.ID])
}

// slotStarted moves the clock of the use cases (they read now) to the start of the slot booked
// at tue10, for the rest of the test: a visit cannot start or end before its slot starts.
func slotStarted(t *testing.T) { t.Helper(); clockAt(t, tue10) }

// clockAt sets the clock of the use cases for the rest of the test.
func clockAt(t *testing.T, at time.Time) {
	t.Helper()
	before := now
	now = at
	t.Cleanup(func() { now = before })
}

// start moves the work order to inProgress, the state completion requires, once its slot has
// started.
func start(t *testing.T, uc *usecase.Scheduling, id string) {
	t.Helper()
	slotStarted(t)
	_, err := uc.ChangeWorkOrderState(context.Background(), id, domain.WorkInProgress)
	require.NoError(t, err)
}

func TestChangeWorkOrderState_Failures(t *testing.T) {
	ctx := context.Background()

	uc, _, _, _, _ := booked(t)
	_, err := uc.ChangeWorkOrderState(ctx, "missing", domain.WorkCompleted)
	assert.ErrorIs(t, err, domain.ErrNotFound)

	uc, _, _, _, w := booked(t)
	_, err = uc.ChangeWorkOrderState(ctx, w.ID, "cancelled")
	assert.True(t, domain.IsValidation(err), "cancelling goes through the appointment")

	for _, step := range []string{"UpdateWorkOrder", "SetAppointmentStatus"} {
		uc, repo, _, _, w := booked(t)
		start(t, uc, w.ID)
		repo.fail[step] = errBoom
		_, err = uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkCompleted)
		assert.ErrorIs(t, err, errBoom, step)
	}

	uc, _, ev, _, w := booked(t)
	start(t, uc, w.ID)
	ev.fail["completed"] = errBoom
	_, err = uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkCompleted)
	assert.ErrorIs(t, err, errBoom)

	uc, repo, _, _, w := booked(t)
	slotStarted(t)
	repo.fail["UpdateWorkOrder"] = errBoom
	_, err = uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkInProgress)
	assert.ErrorIs(t, err, errBoom)
}

func wed10() time.Time { return tue10.Add(24 * time.Hour) }

func TestCancel(t *testing.T) {
	ctx := context.Background()
	uc, repo, ev, a, w := booked(t)

	got, err := uc.Cancel(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.AppointmentCancelled, got.Status)
	assert.Equal(t, domain.WorkCancelled, repo.works[w.ID].State)
	assert.Equal(t, domain.AppointmentCancelled, repo.statuses[a.ID])
	assert.Equal(t, []string{"appointment-cancelled", "workorder-cancelled"}, ev.log)

	again, err := uc.Cancel(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, a.ID, again.ID)
	assert.Equal(t, []string{"appointment-cancelled", "workorder-cancelled"}, ev.log, "a repeat records no event")
}

func TestCancel_AWorkOrderInProgressCancelsAndACompletedOneDoesNot(t *testing.T) {
	ctx := context.Background()
	uc, repo, _, a, w := booked(t)
	start(t, uc, w.ID)
	_, err := uc.Cancel(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.WorkCancelled, repo.works[w.ID].State)

	uc, repo, ev, a, w := booked(t)
	start(t, uc, w.ID)
	_, err = uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkCompleted)
	require.NoError(t, err)
	ev.log = nil
	_, err = uc.Cancel(ctx, a.ID)
	assert.ErrorIs(t, err, domain.ErrInvalidTransition)
	assert.Empty(t, ev.log)
	assert.Equal(t, domain.WorkCompleted, repo.works[w.ID].State)
}

func TestCancel_Failures(t *testing.T) {
	ctx := context.Background()
	uc, _, _, _, _ := booked(t)
	_, err := uc.Cancel(ctx, "missing")
	assert.ErrorIs(t, err, domain.ErrNotFound)

	for _, step := range []string{"LockWorkOrderByAppointment", "GetAppointment", "UpdateWorkOrder", "SetAppointmentStatus"} {
		uc, repo, _, a, _ := booked(t)
		repo.fail[step] = errBoom
		_, err := uc.Cancel(ctx, a.ID)
		assert.ErrorIs(t, err, errBoom, step)
	}
	for _, name := range []string{"appointment-cancelled", "workorder-cancelled"} {
		uc, _, ev, a, _ := booked(t)
		ev.fail[name] = errBoom
		_, err := uc.Cancel(ctx, a.ID)
		assert.ErrorIs(t, err, errBoom, name)
	}
}

// A cancel for an erase records the two anonymised events and never the ordinary ones, once (a
// repeat records nothing). Mutation checks: passing anonymised=false from CancelForErasure records the
// ordinary events; dropping either anonymised publish removes its entry from the log.
func TestCancelForErasure_RecordsTheAnonymisedEventsOnly(t *testing.T) {
	ctx := context.Background()
	uc, repo, ev, a, w := booked(t)
	ev.log = nil

	got, err := uc.CancelForErasure(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.AppointmentCancelled, got.Status)
	assert.Equal(t, domain.WorkCancelled, repo.works[w.ID].State)
	assert.Equal(t, []string{"appointment-cancelled-anonymised", "workorder-cancelled-anonymised"}, ev.log)
	require.Len(t, ev.anonymised, 1)
	assert.Equal(t, domain.AppointmentCancelled, ev.anonymised[0].Status)

	_, err = uc.CancelForErasure(ctx, a.ID)
	require.NoError(t, err)
	assert.Len(t, ev.log, 2, "a repeat records no event")
}

func TestCancelForErasure_AnEventFailureRollsTheCancelBack(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"appointment-cancelled-anonymised", "workorder-cancelled-anonymised"} {
		uc, _, ev, a, _ := booked(t)
		ev.fail[name] = errBoom
		_, err := uc.CancelForErasure(ctx, a.ID)
		assert.ErrorIs(t, err, errBoom, name)
	}
}

func TestReschedule_MovesTheSlotKeepingTheTechnician(t *testing.T) {
	ctx := context.Background()
	uc, repo, ev, a, w := booked(t)

	got, err := uc.Reschedule(ctx, a.ID, ports.RescheduleRequest{Start: wed10(), End: wed10().Add(2 * time.Hour)})
	require.NoError(t, err)
	assert.Equal(t, a.TechnicianID, got.TechnicianID, "the visit stays with the technician when they are free")
	assert.Equal(t, wed10(), got.Start)
	assert.Equal(t, w.ID, got.WorkOrderID)
	assert.Equal(t, wed10(), repo.works[w.ID].ScheduledStart)
	assert.Equal(t, wed10().Add(2*time.Hour), repo.works[w.ID].ScheduledEnd)
	assert.Equal(t, []string{"appointment-rescheduled", "workorder-rescheduled"}, ev.log)
	require.Len(t, ev.moved, 1)
	assert.Equal(t, tue10, ev.moved[0][1].Start, "the event carries the slot it left")
	assert.Equal(t, wed10(), ev.moved[0][0].Start)
}

func TestReschedule_FallsBackToAnotherTechnicianAndHonoursARequest(t *testing.T) {
	ctx := context.Background()
	slot := ports.RescheduleRequest{Start: wed10(), End: wed10().Add(2 * time.Hour)}

	uc, repo, _, a, _ := booked(t) // booked on TECH-001, the first in id order
	repo.moveErrs = []error{domain.ErrSlotUnavailable}
	got, err := uc.Reschedule(ctx, a.ID, slot)
	require.NoError(t, err)
	assert.Equal(t, "TECH-002", got.TechnicianID)
	assert.Equal(t, []string{"TECH-002"}, repo.moves)

	uc, _, _, a, _ = booked(t)
	slot.TechnicianID = "TECH-002"
	got, err = uc.Reschedule(ctx, a.ID, slot)
	require.NoError(t, err)
	assert.Equal(t, "TECH-002", got.TechnicianID, "a requested technician wins")

	uc, repo, _, a, _ = booked(t)
	repo.moveErrs = []error{domain.ErrSlotUnavailable}
	_, err = uc.Reschedule(ctx, a.ID, slot)
	assert.ErrorIs(t, err, domain.ErrSlotUnavailable, "the requested technician is the only candidate")

	uc, repo, _, a, _ = booked(t)
	repo.moveErrs = []error{domain.ErrSlotUnavailable, domain.ErrSlotUnavailable}
	slot.TechnicianID = ""
	_, err = uc.Reschedule(ctx, a.ID, slot)
	assert.ErrorIs(t, err, domain.ErrSlotUnavailable, "every technician is taken")
}

func TestReschedule_TheSameSlotChangesNothing(t *testing.T) {
	uc, repo, ev, a, _ := booked(t)
	got, err := uc.Reschedule(context.Background(), a.ID, ports.RescheduleRequest{Start: tue10, End: tue10.Add(2 * time.Hour)})
	require.NoError(t, err)
	assert.Equal(t, a.TechnicianID, got.TechnicianID)
	assert.Empty(t, ev.log)
	assert.Empty(t, repo.moves)
}

func TestReschedule_Refusals(t *testing.T) {
	ctx := context.Background()
	slot := ports.RescheduleRequest{Start: wed10(), End: wed10().Add(2 * time.Hour)}

	uc, _, _, a, _ := booked(t)
	_, err := uc.Reschedule(ctx, a.ID, ports.RescheduleRequest{Start: wed10().Add(30 * time.Minute), End: wed10().Add(150 * time.Minute)})
	assert.True(t, domain.IsValidation(err), "off the grid")

	bad := slot
	bad.TechnicianID = "nobody"
	_, err = uc.Reschedule(ctx, a.ID, bad)
	assert.True(t, domain.IsValidation(err))

	_, err = uc.Reschedule(ctx, "missing", slot)
	assert.ErrorIs(t, err, domain.ErrNotFound)

	uc, repo, _, a, w := booked(t)
	start(t, uc, w.ID)
	_, err = uc.Reschedule(ctx, a.ID, slot)
	assert.ErrorIs(t, err, domain.ErrInvalidTransition, "a job in progress does not move")
	assert.Equal(t, tue10, repo.works[w.ID].ScheduledStart)

	uc, _, _, a, _ = booked(t)
	_, err = uc.Cancel(ctx, a.ID)
	require.NoError(t, err)
	_, err = uc.Reschedule(ctx, a.ID, slot)
	assert.ErrorIs(t, err, domain.ErrInvalidTransition, "a cancelled appointment does not move")
}

func TestReschedule_Failures(t *testing.T) {
	ctx := context.Background()
	slot := ports.RescheduleRequest{Start: wed10(), End: wed10().Add(2 * time.Hour)}
	for _, step := range []string{"GetAppointment", "LockWorkOrderByAppointment", "MoveAppointment", "UpdateWorkOrder", "ListTechnicians"} {
		uc, repo, _, a, _ := booked(t)
		repo.fail[step] = errBoom
		_, err := uc.Reschedule(ctx, a.ID, slot)
		assert.ErrorIs(t, err, errBoom, step)
	}
	for _, name := range []string{"appointment-rescheduled", "workorder-rescheduled"} {
		uc, _, ev, a, _ := booked(t)
		ev.fail[name] = errBoom
		_, err := uc.Reschedule(ctx, a.ID, slot)
		assert.ErrorIs(t, err, errBoom, name)
	}
	uc, repo, _, a, _ := booked(t)
	repo.fail["GetAppointment#2"] = errBoom // the read inside the transaction, after the one that orders the candidates
	_, err := uc.Reschedule(ctx, a.ID, slot)
	assert.ErrorIs(t, err, errBoom, "the locked read fails")

	uc, repo, _, a, _ = booked(t)
	repo.fail["GetAppointment"] = errBoom
	slot.TechnicianID = "TECH-001"
	_, err = uc.Reschedule(ctx, a.ID, slot)
	assert.ErrorIs(t, err, errBoom, "the requested-technician path reads the appointment too")
}

func TestReschedule_ACancelledOrCompletedAppointmentOpensNoTransaction(t *testing.T) {
	ctx := context.Background()
	slot := ports.RescheduleRequest{Start: wed10(), End: wed10().Add(2 * time.Hour)}
	for _, final := range []string{domain.AppointmentCancelled, domain.AppointmentCompleted} {
		uc, _, _, tm := setup()
		a, w, err := uc.Book(ctx, ports.BookingRequest{Start: tue10, End: tue10.Add(2 * time.Hour), OrderID: "o"})
		require.NoError(t, err)
		if final == domain.AppointmentCancelled {
			_, err = uc.Cancel(ctx, a.ID)
		} else {
			start(t, uc, w.ID)
			_, err = uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkCompleted)
		}
		require.NoError(t, err)

		before := tm.runs
		_, err = uc.Reschedule(ctx, a.ID, slot)
		assert.ErrorIs(t, err, domain.ErrInvalidTransition, final)
		assert.Equal(t, before, tm.runs, "%s: refused before any transaction, not once per technician", final)
	}
}

func TestReschedule_AnInProgressJobOpensOneTransactionNotOnePerTechnician(t *testing.T) {
	ctx := context.Background()
	uc, _, _, tm := setup()
	a, w, err := uc.Book(ctx, ports.BookingRequest{Start: tue10, End: tue10.Add(2 * time.Hour), OrderID: "o"})
	require.NoError(t, err)
	start(t, uc, w.ID)

	before := tm.runs
	_, err = uc.Reschedule(ctx, a.ID, ports.RescheduleRequest{Start: wed10(), End: wed10().Add(2 * time.Hour)})
	assert.ErrorIs(t, err, domain.ErrInvalidTransition)
	assert.Equal(t, before+1, tm.runs, "the first invalid transition ends the loop")
}

func TestReschedule_TheAfterLockHookRunsInEachAttemptWhenSet(t *testing.T) {
	var hooked []string
	repo, ev, tm := newRepo(), &fakeEvents{fail: map[string]error{}}, &fakeTM{}
	uc := usecase.New(repo, tm, ev, repo.wfm, usecase.WithClock(func() time.Time { return now }),
		usecase.WithAfterLockHook(func(_ context.Context, id string) { hooked = append(hooked, id) }))
	a, _, err := uc.Book(context.Background(), ports.BookingRequest{Start: tue10, End: tue10.Add(2 * time.Hour), OrderID: "o"})
	require.NoError(t, err)
	_, err = uc.Reschedule(context.Background(), a.ID, ports.RescheduleRequest{Start: wed10(), End: wed10().Add(2 * time.Hour)})
	require.NoError(t, err)
	assert.Equal(t, []string{a.ID}, hooked)
}

func (r *fakeRepo) CreateTechnician(_ context.Context, t *domain.Technician) error {
	if err := r.fail["CreateTechnician"]; err != nil {
		return err
	}
	r.saved = append(r.saved, *t)
	return nil
}

func (r *fakeRepo) UpdateTechnician(_ context.Context, t *domain.Technician) error {
	if err := r.fail["UpdateTechnician"]; err != nil {
		return err
	}
	r.saved = append(r.saved, *t)
	return nil
}

func TestAssignTechnician_MovesTheWorkOrderAndTheAppointmentAndRecordsTwoEvents(t *testing.T) {
	uc, repo, ev, a, w := booked(t) // TECH-001, Tuesday 10:00
	got, err := uc.AssignTechnician(context.Background(), w.ID, "TECH-002")
	require.NoError(t, err)
	assert.Equal(t, "TECH-002", got.TechnicianID)
	assert.Equal(t, domain.WorkAcknowledged, got.State)
	assert.Equal(t, "TECH-002", repo.works[w.ID].TechnicianID)
	assert.Equal(t, "TECH-002", repo.apps[a.ID].TechnicianID)
	assert.Equal(t, tue10, repo.apps[a.ID].Start, "the slot does not change")
	assert.Equal(t, []string{"workorder-assigned", "appointment-reassigned"}, ev.log)
	assert.Equal(t, [][2]string{{"TECH-002", "TECH-001"}}, ev.assigned)
	require.Len(t, ev.reassigned, 1)
	assert.Equal(t, "TECH-002", ev.reassigned[0][0].TechnicianID)
	assert.Equal(t, "TECH-001", ev.reassigned[0][1].TechnicianID, "the event carries the technician it left")
	assert.Equal(t, []string{"TECH-002"}, repo.locks[len(repo.locks)-1:], "the target technician was locked")
}

func TestAssignTechnician_TheCurrentTechnicianChangesNothingInAnyState(t *testing.T) {
	uc, repo, ev, _, w := booked(t)
	locks := len(repo.locks)
	for _, state := range []string{domain.WorkAcknowledged, domain.WorkInProgress} {
		if state == domain.WorkInProgress {
			start(t, uc, w.ID)
		}
		got, err := uc.AssignTechnician(context.Background(), w.ID, "TECH-001")
		require.NoError(t, err, state)
		assert.Equal(t, "TECH-001", got.TechnicianID)
		assert.Equal(t, state, got.State)
	}
	assert.Empty(t, ev.log)
	assert.Empty(t, repo.moves)
	assert.Len(t, repo.locks, locks, "no technician lock for a repeat")
}

func TestAssignTechnician_TheCurrentTechnicianIsANoOpForCancelledAndCompletedWorkOrders(t *testing.T) {
	ctx := context.Background()
	for _, state := range []string{domain.WorkCancelled, domain.WorkCompleted} {
		t.Run(state, func(t *testing.T) {
			uc, repo, ev, a, w := booked(t)
			switch state {
			case domain.WorkCancelled:
				_, err := uc.Cancel(ctx, a.ID)
				require.NoError(t, err)
			default:
				start(t, uc, w.ID)
				_, err := uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkCompleted)
				require.NoError(t, err)
			}
			require.Equal(t, state, repo.works[w.ID].State)
			events, locks, moves := len(ev.log), len(repo.locks), len(repo.moves)

			got, err := uc.AssignTechnician(ctx, w.ID, "TECH-001")

			require.NoError(t, err, "a repeat of the current technician is a 200 whatever the state")
			assert.Equal(t, "TECH-001", got.TechnicianID)
			assert.Equal(t, state, got.State)
			assert.Len(t, ev.log, events, "no event recorded")
			assert.Len(t, repo.locks, locks, "no technician lock")
			assert.Len(t, repo.moves, moves, "nothing written")
			// A different technician is still refused in that state.
			_, err = uc.AssignTechnician(ctx, w.ID, "TECH-002")
			assert.ErrorIs(t, err, domain.ErrInvalidTransition)
		})
	}
}

func TestAssignTechnician_UsesTheAppointmentsStoredPlace(t *testing.T) {
	ctx := context.Background()
	uc, repo, _, _ := setup()
	repo.techs = []domain.Technician{crew("TECH-001"),
		{ID: "TECH-D", Shifts: domain.WorkWeek(8, 16), Areas: []string{"delft"}}}
	_, w, err := uc.Book(ctx, ports.BookingRequest{Start: tue10, End: tue10.Add(2 * time.Hour), TechnicianID: "TECH-001", Place: domain.Place{City: "Delft"}})
	require.NoError(t, err)
	got, err := uc.AssignTechnician(ctx, w.ID, "TECH-D")
	require.NoError(t, err)
	assert.Equal(t, "TECH-D", got.TechnicianID, "an area technician takes an appointment booked for their city")

	// A place-less appointment is covered only by '*' technicians.
	uc, repo, _, _ = setup()
	repo.techs = []domain.Technician{crew("TECH-001"),
		{ID: "TECH-D", Shifts: domain.WorkWeek(8, 16), Areas: []string{"delft"}}}
	_, w, err = uc.Book(ctx, ports.BookingRequest{Start: tue10, End: tue10.Add(2 * time.Hour), TechnicianID: "TECH-001"})
	require.NoError(t, err)
	_, err = uc.AssignTechnician(ctx, w.ID, "TECH-D")
	assert.ErrorIs(t, err, domain.ErrSlotUnavailable)
	assert.Equal(t, "TECH-001", repo.works[w.ID].TechnicianID)
}

func TestAssignTechnician_Refusals(t *testing.T) {
	ctx := context.Background()

	uc, _, _, _, _ := booked(t)
	_, err := uc.AssignTechnician(ctx, "missing", "TECH-002")
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = uc.AssignTechnician(ctx, "x", "")
	assert.True(t, domain.IsValidation(err))
	_, err = uc.AssignTechnician(ctx, "x", "nobody")
	assert.True(t, domain.IsValidation(err))

	// Off shift in that slot: the locked row is re-checked.
	uc, repo, ev, _, w := booked(t)
	repo.techs[0].Shifts = nil // TECH-002 is first in newRepo
	_, err = uc.AssignTechnician(ctx, w.ID, "TECH-002")
	assert.ErrorIs(t, err, domain.ErrSlotUnavailable)
	assert.Empty(t, ev.log)
	assert.Equal(t, "TECH-001", repo.works[w.ID].TechnicianID)

	// The slot was taken by a booking first: the unique index says so.
	uc, repo, ev, _, w = booked(t)
	repo.moveErrs = []error{domain.ErrSlotUnavailable}
	_, err = uc.AssignTechnician(ctx, w.ID, "TECH-002")
	assert.ErrorIs(t, err, domain.ErrSlotUnavailable)
	assert.Empty(t, ev.log)

	// Only an acknowledged work order is reassigned.
	for _, state := range []string{domain.WorkInProgress, domain.WorkCompleted, domain.WorkCancelled} {
		uc, repo, ev, a, w := booked(t)
		var err error
		switch state {
		case domain.WorkCancelled:
			_, err = uc.Cancel(ctx, a.ID)
		default:
			start(t, uc, w.ID)
			if state == domain.WorkCompleted {
				_, err = uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkCompleted)
			}
		}
		require.NoError(t, err)
		ev.log = nil
		_, err = uc.AssignTechnician(ctx, w.ID, "TECH-002")
		assert.ErrorIs(t, err, domain.ErrInvalidTransition, state)
		assert.Empty(t, ev.log, state)
		assert.Equal(t, "TECH-001", repo.works[w.ID].TechnicianID, state)
		assert.Empty(t, repo.moves, state)
	}
}

func TestAssignTechnician_Failures(t *testing.T) {
	ctx := context.Background()
	for _, step := range []string{"GetTechnician", "LockWorkOrder", "GetAppointment", "LockTechnicianShared", "MoveAppointment", "UpdateWorkOrder"} {
		uc, repo, _, _, w := booked(t)
		repo.fail[step] = errBoom
		_, err := uc.AssignTechnician(ctx, w.ID, "TECH-002")
		assert.ErrorIs(t, err, errBoom, step)
	}
	for _, name := range []string{"workorder-assigned", "appointment-reassigned"} {
		uc, _, ev, _, w := booked(t)
		ev.fail[name] = errBoom
		_, err := uc.AssignTechnician(ctx, w.ID, "TECH-002")
		assert.ErrorIs(t, err, errBoom, name)
	}
}

func TestAssignTechnician_TheHooksRunInTheTransaction(t *testing.T) {
	var after, before []string
	repo, ev, tm := newRepo(), &fakeEvents{fail: map[string]error{}}, &fakeTM{}
	uc := usecase.New(repo, tm, ev, repo.wfm, usecase.WithClock(func() time.Time { return now }),
		usecase.WithAfterLockHook(func(_ context.Context, id string) { after = append(after, id) }),
		usecase.WithBeforeTechnicianLockHook(func(_ context.Context, id string) { before = append(before, id) }))
	a, w, err := uc.Book(context.Background(), ports.BookingRequest{Start: tue10, End: tue10.Add(2 * time.Hour), TechnicianID: "TECH-001"})
	require.NoError(t, err)
	before = nil
	_, err = uc.AssignTechnician(context.Background(), w.ID, "TECH-002")
	require.NoError(t, err)
	assert.Equal(t, []string{a.ID}, after, "after the work order lock, with the appointment id")
	assert.Equal(t, []string{"TECH-002"}, before, "before the technician lock")
}

func TestCancelForOrder(t *testing.T) {
	ctx := context.Background()
	uc, repo, ev, a, w := booked(t)
	repo.apps["other"] = domain.Appointment{ID: "other", OrderID: "o2", Status: domain.AppointmentConfirmed}

	require.NoError(t, uc.CancelForOrder(ctx, "o"))
	assert.Equal(t, domain.AppointmentCancelled, repo.statuses[a.ID])
	assert.Equal(t, domain.WorkCancelled, repo.works[w.ID].State)
	assert.Equal(t, []string{"appointment-cancelled", "workorder-cancelled"}, ev.log)
	assert.NotContains(t, repo.statuses, "other", "another order's appointment is not touched")
	assert.Equal(t, ports.AppointmentFilter{OrderID: "o", Status: domain.AppointmentConfirmed, Limit: 100}, repo.filterSeen)

	require.NoError(t, uc.CancelForOrder(ctx, "o"), "a redelivery changes nothing")
	assert.Equal(t, []string{"appointment-cancelled", "workorder-cancelled"}, ev.log)
	require.NoError(t, uc.CancelForOrder(ctx, "unknown-order"), "an order without appointments has nothing to release")
}

func TestCancelForOrder_ACompletedAppointmentStaysAndOthersAreCancelled(t *testing.T) {
	ctx := context.Background()
	uc, repo, ev, a, w := booked(t)
	start(t, uc, w.ID)
	_, err := uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkCompleted)
	require.NoError(t, err)
	// The listing is of confirmed appointments: make the completed one look confirmed, as when it completed
	// right after the listing was read.
	repo.statuses[a.ID] = domain.AppointmentConfirmed
	ev.log = nil

	require.NoError(t, uc.CancelForOrder(ctx, "o"))
	assert.Equal(t, domain.WorkCompleted, repo.works[w.ID].State)
	assert.Empty(t, ev.log)
}

func TestCancelForOrder_Failures(t *testing.T) {
	ctx := context.Background()
	uc, _, _, _, _ := booked(t)
	var v *domain.ValidationError
	assert.ErrorAs(t, uc.CancelForOrder(ctx, "  "), &v)

	uc, repo, _, _, _ := booked(t)
	repo.fail["ListAppointments"] = errBoom
	assert.ErrorIs(t, uc.CancelForOrder(ctx, "o"), errBoom)

	uc, repo, _, _, _ = booked(t)
	repo.fail["UpdateWorkOrder"] = errBoom
	assert.ErrorIs(t, uc.CancelForOrder(ctx, "o"), errBoom, "a failed cancel is returned so the event is retried")
}
