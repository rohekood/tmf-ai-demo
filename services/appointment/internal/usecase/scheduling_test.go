package usecase_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	techs    []domain.Technician
	booked   []domain.BookedSlot
	created  []domain.Appointment
	works    map[string]domain.WorkOrder
	statuses map[string]string
	// createErrs are returned by successive CreateAppointment calls (nil entries succeed).
	createErrs []error
	fail       map[string]error
	filterSeen any
}

func newRepo() *fakeRepo {
	return &fakeRepo{
		techs: []domain.Technician{{ID: "TECH-002"}, {ID: "TECH-001"}},
		works: map[string]domain.WorkOrder{}, statuses: map[string]string{}, fail: map[string]error{},
	}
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
	r.works[w.ID] = *w
	return nil
}

func (r *fakeRepo) GetAppointment(_ context.Context, id string) (*domain.Appointment, error) {
	return &domain.Appointment{ID: id}, r.fail["GetAppointment"]
}

func (r *fakeRepo) ListAppointments(_ context.Context, f ports.AppointmentFilter) ([]*domain.Appointment, int, error) {
	r.filterSeen = f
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
	return nil
}

type fakeTM struct{ runs int }

func (m *fakeTM) Run(ctx context.Context, fn func(context.Context) error) error {
	m.runs++
	return fn(ctx)
}

type fakeEvents struct {
	log  []string
	fail map[string]error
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

func setup() (*usecase.Scheduling, *fakeRepo, *fakeEvents, *fakeTM) {
	repo, ev, tm := newRepo(), &fakeEvents{fail: map[string]error{}}, &fakeTM{}
	n := 0
	uc := usecase.New(repo, tm, ev,
		usecase.WithClock(func() time.Time { return now }),
		usecase.WithIDGenerator(func() string { n++; return fmt.Sprintf("id-%d", n) }),
		usecase.WithCalendar(domain.DefaultCalendar()))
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

// start moves the work order to inProgress, the state completion requires.
func start(t *testing.T, uc *usecase.Scheduling, id string) {
	t.Helper()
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
	assert.True(t, domain.IsValidation(err))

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
	repo.fail["UpdateWorkOrder"] = errBoom
	_, err = uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkInProgress)
	assert.ErrorIs(t, err, errBoom)
}
