package usecase_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/appointment/internal/core/domain"
	"tmf/services/appointment/internal/core/ports"
	"tmf/services/appointment/internal/usecase"
)

func TestBook_DispatchesTheWorkOrderToTheWorkforceSystem(t *testing.T) {
	uc, repo, _, _ := setup()
	a, w, err := uc.Book(context.Background(), ports.BookingRequest{
		Start: tue10, End: tue10.Add(2 * time.Hour), CustomerID: "cust-1", OrderID: "ord-1", PlaceID: "place-1",
		Place: domain.Place{City: " Berlin ", Postcode: " 10115 "},
	})
	require.NoError(t, err)

	assert.Equal(t, []string{"dispatch:" + w.ID}, repo.wfm.calls)
	got, ok := repo.wfm.Dispatched(w.ID)
	require.True(t, ok)
	assert.Equal(t, ports.DispatchRequest{
		WorkOrderID: w.ID, AppointmentID: a.ID, TechnicianID: "TECH-001", WorkType: domain.WorkTypeInstallation,
		Start: tue10, End: tue10.Add(2 * time.Hour), CustomerID: "cust-1", OrderID: "ord-1", PlaceID: "place-1",
		Place: domain.Place{City: "Berlin", Postcode: "10115"}, UpdatedAt: now,
	}, got)
}

func TestBook_ARefusalOfTheWorkforceSystem(t *testing.T) {
	ctx := context.Background()
	req := ports.BookingRequest{Start: tue10, End: tue10.Add(2 * time.Hour)}

	t.Run("an unavailable system fails the booking and nothing is tried twice", func(t *testing.T) {
		uc, repo, ev, _ := setup()
		repo.wfm.fail["Dispatch"] = domain.ErrWorkforceUnavailable
		_, _, err := uc.Book(ctx, req)
		assert.ErrorIs(t, err, domain.ErrWorkforceUnavailable)
		assert.Len(t, repo.wfm.calls, 1)
		assert.Empty(t, ev.log, "the events of a failed booking are never recorded")
	})
	t.Run("a technician it cannot give the slot to moves the booking to the next one", func(t *testing.T) {
		uc, repo, _, _ := setup()
		repo.wfm.failTech["TECH-001"] = domain.ErrSlotUnavailable
		a, _, err := uc.Book(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, "TECH-002", a.TechnicianID)
		assert.Len(t, repo.wfm.calls, 2)
	})
	t.Run("a slot nobody can take is a conflict", func(t *testing.T) {
		uc, repo, _, _ := setup()
		repo.wfm.fail["Dispatch"] = domain.ErrSlotUnavailable
		_, _, err := uc.Book(ctx, req)
		assert.ErrorIs(t, err, domain.ErrSlotUnavailable)
	})
}

func TestCancel_WithdrawsTheWorkOrderFromTheWorkforceSystem(t *testing.T) {
	ctx := context.Background()
	uc, repo, _, a, w := booked(t)
	repo.wfm.calls = nil

	_, err := uc.Cancel(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"cancel:" + w.ID}, repo.wfm.calls)
	_, held := repo.wfm.Dispatched(w.ID)
	assert.False(t, held)

	_, err = uc.Cancel(ctx, a.ID)
	require.NoError(t, err)
	assert.Len(t, repo.wfm.calls, 1, "cancelling a cancelled appointment does not call the system again")

	uc, repo, ev, a, _ := booked(t)
	repo.wfm.fail["CancelDispatch"] = domain.ErrWorkforceUnavailable
	_, err = uc.Cancel(ctx, a.ID)
	assert.ErrorIs(t, err, domain.ErrWorkforceUnavailable)
	assert.Empty(t, ev.log, "no cancellation event when the system could not withdraw the job")
}

func TestReschedule_DispatchesTheNewVersion(t *testing.T) {
	ctx := context.Background()
	uc, repo, _, a, w := booked(t)
	repo.wfm.calls = nil
	end := wed10().Add(2 * time.Hour)

	_, err := uc.Reschedule(ctx, a.ID, ports.RescheduleRequest{Start: wed10(), End: end})
	require.NoError(t, err)
	assert.Equal(t, []string{"dispatch:" + w.ID}, repo.wfm.calls)
	got, _ := repo.wfm.Dispatched(w.ID)
	assert.Equal(t, wed10(), got.Start)
	assert.Equal(t, end, got.End)

	repo.wfm.calls = nil
	_, err = uc.Reschedule(ctx, a.ID, ports.RescheduleRequest{Start: wed10(), End: end})
	require.NoError(t, err)
	assert.Empty(t, repo.wfm.calls, "a move to the slot it already holds is not dispatched")

	uc, repo, ev, a, _ := booked(t)
	repo.wfm.fail["Dispatch"] = domain.ErrWorkforceUnavailable
	_, err = uc.Reschedule(ctx, a.ID, ports.RescheduleRequest{Start: wed10(), End: end})
	assert.ErrorIs(t, err, domain.ErrWorkforceUnavailable)
	assert.Empty(t, ev.log)
}

func TestAssignTechnician_DispatchesTheWorkOrderToTheNewTechnician(t *testing.T) {
	ctx := context.Background()
	uc, repo, _, _, w := booked(t)
	repo.wfm.calls = nil

	_, err := uc.AssignTechnician(ctx, w.ID, "TECH-002")
	require.NoError(t, err)
	assert.Equal(t, []string{"dispatch:" + w.ID}, repo.wfm.calls)
	got, _ := repo.wfm.Dispatched(w.ID)
	assert.Equal(t, "TECH-002", got.TechnicianID)

	repo.wfm.calls = nil
	_, err = uc.AssignTechnician(ctx, w.ID, "TECH-002")
	require.NoError(t, err)
	assert.Empty(t, repo.wfm.calls, "the current technician changes nothing and calls nothing")

	uc, repo, ev, _, w := booked(t)
	repo.wfm.fail["Dispatch"] = domain.ErrWorkforceUnavailable
	_, err = uc.AssignTechnician(ctx, w.ID, "TECH-002")
	assert.ErrorIs(t, err, domain.ErrWorkforceUnavailable)
	assert.Empty(t, ev.log)
}

func TestTechniciansAreReadThroughTheWorkforceSystem(t *testing.T) {
	uc, _, _, _ := setup()
	ctx := context.Background()
	got, err := uc.ListTechnicians(ctx)
	require.NoError(t, err)
	assert.Len(t, got, 2)
	one, err := uc.GetTechnician(ctx, "TECH-001")
	require.NoError(t, err)
	assert.Equal(t, "TECH-001", one.ID)

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = uc.ListTechnicians(cancelled)
	assert.ErrorIs(t, err, context.Canceled, "the adapter's context error is passed on")
}

// Without a local crew (a real workforce system owns the technicians) the admin writes are refused.
func TestEditingTheCrewNeedsALocalCrew(t *testing.T) {
	repo := newRepo()
	uc := usecase.New(repo, &fakeTM{}, &fakeEvents{fail: map[string]error{}}, repo.wfm,
		usecase.WithClock(func() time.Time { return now }))
	ctx := context.Background()

	_, err := uc.CreateTechnician(ctx, crew("TECH-009"))
	assert.ErrorIs(t, err, domain.ErrNotSupported)
	_, err = uc.UpdateTechnician(ctx, crew("TECH-001"))
	assert.ErrorIs(t, err, domain.ErrNotSupported)
	assert.Empty(t, repo.saved)

	got, err := uc.ListTechnicians(ctx)
	require.NoError(t, err)
	assert.Len(t, got, 2, "reading the crew still works")
}

// blockingWFM is a workforce system that, once block is set, never answers: every Dispatch and
// CancelDispatch waits for its context to end, then returns that context's error. Before that it
// delegates to the wrapped system.
type blockingWFM struct {
	ports.Workforce
	block     bool
	deadlines chan time.Time
}

// errNoDeadline is what a call without a deadline on its context gets after noDeadlineWait: a
// call site that lost the deadline fails fast with this message, not at the go test timeout.
var errNoDeadline = errors.New("blockingWFM: the call reached the workforce system without a deadline on its context")

// noDeadlineWait is how long a call with no deadline waits for its caller to give up.
const noDeadlineWait = 2 * time.Second

func (b *blockingWFM) wait(ctx context.Context) error {
	d, ok := ctx.Deadline()
	if ok {
		b.deadlines <- d
	}
	var safety <-chan time.Time
	if !ok {
		safety = time.After(noDeadlineWait)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-safety:
		return errNoDeadline
	}
}

func (b *blockingWFM) Dispatch(ctx context.Context, d ports.DispatchRequest) error {
	if !b.block {
		return b.Workforce.Dispatch(ctx, d)
	}
	return b.wait(ctx)
}

func (b *blockingWFM) CancelDispatch(ctx context.Context, id string) error {
	if !b.block {
		return b.Workforce.CancelDispatch(ctx, id)
	}
	return b.wait(ctx)
}

// rollbackTM is a transaction manager that undoes what the fake repository stored when the
// function fails, as the database does.
type rollbackTM struct {
	repo        *fakeRepo
	rolledBack  int
	committedOK int
}

func (m *rollbackTM) Run(ctx context.Context, fn func(context.Context) error) error {
	apps, works, statuses, created := maps.Clone(m.repo.apps), maps.Clone(m.repo.works), maps.Clone(m.repo.statuses), m.repo.created
	if err := fn(ctx); err != nil {
		m.repo.apps, m.repo.works, m.repo.statuses, m.repo.created = apps, works, statuses, created
		m.rolledBack++
		return err
	}
	m.committedOK++
	return nil
}

// withBlockingWFM books on a healthy system, then swaps in one that never answers.
func withBlockingWFM(t *testing.T, opts ...usecase.Option) (*usecase.Scheduling, *fakeRepo, *fakeEvents, *rollbackTM, *blockingWFM, *domain.Appointment, *domain.WorkOrder) {
	t.Helper()
	repo, ev := newRepo(), &fakeEvents{fail: map[string]error{}}
	tm := &rollbackTM{repo: repo}
	b := &blockingWFM{Workforce: repo.wfm, deadlines: make(chan time.Time, 8)}
	n := 0
	opts = append([]usecase.Option{
		usecase.WithClock(func() time.Time { return now }),
		usecase.WithIDGenerator(func() string { n++; return fmt.Sprintf("id-%d", n) }),
		usecase.WithLocalCrew()}, opts...)
	uc := usecase.New(repo, tm, ev, b, opts...)
	a, w, err := uc.Book(context.Background(), ports.BookingRequest{Start: tue10, End: tue10.Add(2 * time.Hour), OrderID: "o"})
	require.NoError(t, err)
	ev.log, tm.rolledBack = nil, 0
	b.block = true
	return uc, repo, ev, tm, b, a, w
}

func TestWorkforceCalls_AreCutOffByTheDeadlineAndTheTransactionRollsBack(t *testing.T) {
	ctx := context.Background()
	req := ports.BookingRequest{Start: wed10(), End: wed10().Add(2 * time.Hour), OrderID: "o2"}

	t.Run("a booking is not persisted", func(t *testing.T) {
		repo, ev := newRepo(), &fakeEvents{fail: map[string]error{}}
		tm := &rollbackTM{repo: repo}
		b := &blockingWFM{Workforce: repo.wfm, block: true, deadlines: make(chan time.Time, 8)}
		uc := usecase.New(repo, tm, ev, b, usecase.WithClock(func() time.Time { return now }), usecase.WithWorkforceTimeout(30*time.Millisecond))
		start := time.Now()
		_, _, err := uc.Book(ctx, req)
		assert.ErrorIs(t, err, domain.ErrWorkforceUnavailable)
		assert.Less(t, time.Since(start), 2*time.Second, "the blocked call was cut off")
		assert.Equal(t, 1, tm.rolledBack, "a deadline is not retried on the next technician")
		assert.Empty(t, repo.apps, "no appointment persisted")
		assert.Empty(t, repo.works, "no work order persisted")
		assert.Empty(t, repo.created)
		assert.Empty(t, ev.log, "no event recorded")
	})
	t.Run("a cancellation is not persisted", func(t *testing.T) {
		uc, repo, ev, tm, _, a, w := withBlockingWFM(t, usecase.WithWorkforceTimeout(30*time.Millisecond))
		_, err := uc.Cancel(ctx, a.ID)
		assert.ErrorIs(t, err, domain.ErrWorkforceUnavailable)
		assert.Equal(t, 1, tm.rolledBack)
		assert.Equal(t, domain.AppointmentConfirmed, repo.apps[a.ID].Status)
		assert.Equal(t, domain.WorkAcknowledged, repo.works[w.ID].State)
		assert.Empty(t, ev.log)
	})
	t.Run("a reschedule is not persisted", func(t *testing.T) {
		uc, repo, ev, tm, _, a, _ := withBlockingWFM(t, usecase.WithWorkforceTimeout(30*time.Millisecond))
		_, err := uc.Reschedule(ctx, a.ID, ports.RescheduleRequest{Start: wed10(), End: wed10().Add(2 * time.Hour)})
		assert.ErrorIs(t, err, domain.ErrWorkforceUnavailable)
		assert.Equal(t, 1, tm.rolledBack)
		assert.Equal(t, tue10, repo.apps[a.ID].Start)
		assert.Empty(t, ev.log)
	})
	t.Run("an assignment is not persisted", func(t *testing.T) {
		uc, repo, ev, tm, _, a, w := withBlockingWFM(t, usecase.WithWorkforceTimeout(30*time.Millisecond))
		_, err := uc.AssignTechnician(ctx, w.ID, "TECH-002")
		assert.ErrorIs(t, err, domain.ErrWorkforceUnavailable)
		assert.Equal(t, 1, tm.rolledBack)
		assert.Equal(t, "TECH-001", repo.apps[a.ID].TechnicianID)
		assert.Empty(t, ev.log)
	})
}

func TestWorkforceCalls_DeadlineDefaultsToFiveSeconds(t *testing.T) {
	for name, opts := range map[string][]usecase.Option{"unset": nil, "not positive": {usecase.WithWorkforceTimeout(0)}} {
		t.Run(name, func(t *testing.T) {
			uc, _, _, _, b, a, _ := withBlockingWFM(t, opts...)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			start := time.Now()
			go func() { _, err := uc.Cancel(ctx, a.ID); done <- err }()
			d := <-b.deadlines
			cancel() // the caller gives up, which ends the blocked call at once
			assert.ErrorIs(t, <-done, context.Canceled)
			assert.WithinDuration(t, start.Add(usecase.DefaultWorkforceTimeout), d, time.Second)
		})
	}
}

func TestWorkforceCalls_ACancelledCallerIsNotReportedAsAnUnavailableSystem(t *testing.T) {
	uc, _, _, _, b, a, _ := withBlockingWFM(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := uc.Cancel(ctx, a.ID); done <- err }()
	<-b.deadlines
	cancel()
	err := <-done
	assert.ErrorIs(t, err, context.Canceled)
	assert.NotErrorIs(t, err, domain.ErrWorkforceUnavailable)
}

func TestWorkforceCalls_ASlowRefusalKeepsItsMeaning(t *testing.T) {
	repo := newRepo()
	repo.wfm.fail["Dispatch"] = domain.ErrSlotUnavailable
	slow := &slowWFM{fakeWFM: repo.wfm}
	uc := usecase.New(repo, &fakeTM{}, &fakeEvents{fail: map[string]error{}}, slow,
		usecase.WithClock(func() time.Time { return now }), usecase.WithWorkforceTimeout(10*time.Millisecond))
	_, _, err := uc.Book(context.Background(), ports.BookingRequest{Start: tue10, End: tue10.Add(2 * time.Hour)})
	assert.ErrorIs(t, err, domain.ErrSlotUnavailable)
	assert.NotErrorIs(t, err, domain.ErrWorkforceUnavailable)
}

// slowWFM answers after its context ended, with the answer of the wrapped fake.
type slowWFM struct{ *fakeWFM }

func (s *slowWFM) Dispatch(ctx context.Context, d ports.DispatchRequest) error {
	<-ctx.Done()
	return s.fakeWFM.Dispatch(context.Background(), d)
}
