package publisher_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/appointment/internal/adapter/publisher"
	"tmf/services/appointment/internal/adapter/repository"
	"tmf/services/appointment/internal/adapter/workforce/standin"
	"tmf/services/appointment/internal/core/domain"
	"tmf/services/appointment/internal/core/ports"
	"tmf/services/appointment/internal/usecase"
)

// boundedWait is the longest any test below waits for a lock, a goroutine or a database wait to
// show up. Every wait is bounded and fails with a message instead of hanging the run.
const boundedWait = 20 * time.Second

// another is a second use case over the database of f, with its own options, so that a race can
// hold one side open through a hook while the other runs plain.
func (f flow) another(opts ...usecase.Option) *usecase.Scheduling {
	opts = append([]usecase.Option{usecase.WithClock(func() time.Time { return now }), usecase.WithLocalCrew()}, opts...)
	return usecase.New(repository.NewRepo(f.db), repository.NewTransactionManager(f.db), publisher.NewOutboxPublisher(), standin.New(repository.NewRepo(f.db)), opts...)
}

// within runs fn and returns its error, failing the test (instead of hanging) when it does not
// finish in boundedWait.
func within(t *testing.T, what string, fn func() error) error {
	t.Helper()
	res := make(chan error, 1)
	go func() { res <- fn() }()
	select {
	case err := <-res:
		return err
	case <-time.After(boundedWait):
		t.Fatalf("%s did not finish within %s: blocked or deadlocked", what, boundedWait)
		return nil
	}
}

// lockWaiters is how many backends of this test's database are waiting right now for a row lock
// (a not-granted transactionid or tuple lock in pg_locks, joined to pg_stat_activity so that only
// this database counts). Each race test has its own database and exactly one contender, so the
// waiter is the second call.
func (f flow) lockWaiters(t *testing.T) int {
	t.Helper()
	var n int
	require.NoError(t, f.db.Raw(`SELECT count(*) FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
		WHERE NOT l.granted AND l.locktype IN ('transactionid', 'tuple')
		AND a.datname = current_database() AND a.wait_event_type = 'Lock'`).Scan(&n).Error)
	return n
}

// waitingQueries is the SQL text of every backend of this test's database that is waiting right now
// for a row lock and whose query contains every one of the fragments: it says what the waiter was
// doing (the technician read FOR SHARE, or the insert whose foreign key check queues on the
// technician row), and an unrelated waiter does not match.
func (f flow) waitingQueries(t *testing.T, fragments ...string) []string {
	t.Helper()
	var all, qs []string
	require.NoError(t, f.db.Raw(`SELECT a.query FROM pg_stat_activity a
		WHERE a.datname = current_database() AND a.wait_event_type = 'Lock'`).Scan(&all).Error)
next:
	for _, q := range all {
		for _, frag := range fragments {
			if !strings.Contains(q, frag) {
				continue next
			}
		}
		qs = append(qs, q)
	}
	return qs
}

// awaitLockWaiter blocks until a backend whose query contains every fragment is queued on a row
// lock, and fails the test after boundedWait, or as soon as early delivers (the waiting call
// finished instead).
func (f flow) awaitLockWaiter(t *testing.T, what string, early <-chan error, fragments ...string) {
	t.Helper()
	deadline := time.After(boundedWait)
	for {
		select {
		case err := <-early:
			t.Fatalf("%s finished while the lock was held: %v", what, err)
		case <-deadline:
			t.Fatalf("%s never showed up waiting for a lock within %s", what, boundedWait)
		case <-time.After(10 * time.Millisecond):
			if len(f.waitingQueries(t, fragments...)) > 0 {
				return
			}
		}
	}
}

// raceBlocked runs first until it holds the work order lock inside its transaction (the gate), then
// starts second and waits until the database reports it waiting for a lock: that is the proof it is
// queued behind first, with no sleeping. If second finishes instead, or never waits, the test fails
// (the held transaction is released first, so nothing is left blocked). Then first is released and
// both results returned. Every wait is bounded by boundedWait.
func raceBlocked(t *testing.T, f flow, g *lockGate, first, second func() error) (firstErr, secondErr error) {
	t.Helper()
	defer g.open()
	res1, res2 := make(chan error, 1), make(chan error, 1)
	go func() { res1 <- first() }()
	select {
	case n := <-g.entered:
		require.EqualValues(t, 1, n)
	case err := <-res1:
		t.Fatalf("the first call finished without reaching the lock point: %v", err)
	case <-time.After(boundedWait):
		t.Fatalf("the first call never reached the lock point within %s", boundedWait)
	}
	go func() { res2 <- second() }()
	deadline := time.After(boundedWait)
	for waiting := false; !waiting; {
		select {
		case <-g.entered:
			t.Fatal("the second transaction got past the work order lock while the first was open")
		case err := <-res2:
			t.Fatalf("the second call finished while the first held the work order lock open: %v", err)
		case <-deadline:
			t.Fatalf("the second call never showed up waiting for a lock within %s", boundedWait)
		case <-time.After(10 * time.Millisecond):
			waiting = f.lockWaiters(t) > 0
		}
	}
	g.open()
	timeout := time.After(boundedWait + 10*time.Second)
	for i := 0; i < 2; i++ {
		select {
		case firstErr = <-res1:
		case secondErr = <-res2:
		case <-timeout:
			t.Fatal("a call did not finish after the lock was released: deadlock")
		}
	}
	return firstErr, secondErr
}

// A reassignment moves the technician on both rows, keeps the slot, records the two events once with
// the technician it left and the user and correlation id; repeating the current technician records
// nothing.
func TestAssign_MovesBothRowsAndRecordsEachEventOnce(t *testing.T) {
	f := newFlow(t)
	ctx := userCtx()
	a, w, err := f.uc.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), TechnicianID: "TECH-001", OrderID: "ord-1"})
	require.NoError(t, err)

	got, err := f.uc.AssignTechnician(ctx, w.ID, "TECH-002")
	require.NoError(t, err)
	assert.Equal(t, "TECH-002", got.TechnicianID)
	s := f.finalState(t, a.ID)
	assert.Equal(t, "TECH-002", s.ApptTech)
	assert.Equal(t, "TECH-002", s.WOTech)
	assert.Equal(t, tue, s.ApptStart, "the slot is unchanged")
	assert.Equal(t, tue, s.WOStart)
	assert.Equal(t, domain.WorkAcknowledged, s.WOState)
	assert.Equal(t, 1, f.count(t, domain.EvtWorkOrderAssigned))
	assert.Equal(t, 1, f.count(t, domain.EvtAppointmentReassigned))
	assert.Zero(t, f.count(t, domain.EvtAppointmentRescheduled), "the slot did not move: not a reschedule")
	assert.Zero(t, f.count(t, domain.EvtWorkOrderRescheduled))

	var rows []repository.OutboxEventModel
	require.NoError(t, f.db.Where("routing_key IN ?", []string{domain.EvtWorkOrderAssigned, domain.EvtAppointmentReassigned}).Order("id").Find(&rows).Error)
	require.Len(t, rows, 2)
	for _, r := range rows {
		var h map[string]string
		require.NoError(t, json.Unmarshal(r.Headers, &h))
		assert.Equal(t, "alice", h["X-User-ID"])
		assert.Equal(t, "corr-1", h["X-Correlation-ID"])
		var p struct {
			WorkOrder struct {
				ID           string `json:"id"`
				TechnicianID string `json:"technicianId"`
			} `json:"workOrder"`
			Appointment struct {
				ID           string    `json:"id"`
				TechnicianID string    `json:"technicianId"`
				Start        time.Time `json:"startDateTime"`
			} `json:"appointment"`
			Previous struct {
				TechnicianID string    `json:"technicianId"`
				Start        time.Time `json:"startDateTime"`
			} `json:"previous"`
		}
		require.NoError(t, json.Unmarshal(r.Payload, &p))
		assert.Equal(t, "TECH-001", p.Previous.TechnicianID, r.RoutingKey)
		if r.RoutingKey == domain.EvtWorkOrderAssigned {
			assert.Equal(t, w.ID, p.WorkOrder.ID)
			assert.Equal(t, "TECH-002", p.WorkOrder.TechnicianID)
		} else {
			assert.Equal(t, a.ID, p.Appointment.ID)
			assert.Equal(t, "TECH-002", p.Appointment.TechnicianID)
			assert.Equal(t, tue, p.Appointment.Start.UTC())
			assert.Equal(t, tue, p.Previous.Start.UTC(), "the slot it left is the one it holds")
		}
	}

	before := len(f.outbox(t))
	again, err := f.uc.AssignTechnician(ctx, w.ID, "TECH-002")
	require.NoError(t, err)
	assert.Equal(t, "TECH-002", again.TechnicianID)
	assert.Len(t, f.outbox(t), before, "a repeat of the current technician records nothing")
}

// A technician who cannot take the appointment is refused (409) and nothing is written: off shift
// in the slot, not covering the place the appointment was booked for, an area technician for a
// place-less appointment. One who covers the stored place is accepted.
func TestAssign_NeedsAShiftAndTheStoredPlace(t *testing.T) {
	f := newFlow(t)
	ctx := userCtx()
	for _, tech := range []domain.Technician{
		{ID: "TECH-D", Name: "D", Shifts: domain.WorkWeek(8, 16), Areas: []string{"Delft"}},
		{ID: "TECH-U", Name: "U", Shifts: domain.WorkWeek(8, 16), Areas: []string{"Utrecht"}},
		{ID: "TECH-L", Name: "L", Shifts: domain.WorkWeek(12, 16), Areas: []string{domain.AnyArea}}, // starts after the 10:00 slot
	} {
		_, err := f.uc.CreateTechnician(ctx, tech)
		require.NoError(t, err)
	}
	delft := domain.Place{City: "Delft"}
	a, w, err := f.uc.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), TechnicianID: "TECH-001", Place: delft})
	require.NoError(t, err)
	events := len(f.outbox(t))

	for _, tech := range []string{"TECH-U", "TECH-L"} {
		_, err = f.uc.AssignTechnician(ctx, w.ID, tech)
		assert.ErrorIs(t, err, domain.ErrSlotUnavailable, tech)
	}
	assert.Equal(t, "TECH-001", f.finalState(t, a.ID).ApptTech)
	assert.Len(t, f.outbox(t), events, "refusals record nothing")

	_, err = f.uc.AssignTechnician(ctx, w.ID, "TECH-D")
	require.NoError(t, err, "TECH-D covers Delft, the place the appointment was booked for")
	assert.Equal(t, "TECH-D", f.finalState(t, a.ID).WOTech)

	// A place-less appointment is covered by '*' technicians only.
	b, wb, err := f.uc.Book(ctx, ports.BookingRequest{Start: tue.Add(48 * time.Hour), End: tue.Add(50 * time.Hour), TechnicianID: "TECH-001"})
	require.NoError(t, err)
	_, err = f.uc.AssignTechnician(ctx, wb.ID, "TECH-D")
	assert.ErrorIs(t, err, domain.ErrSlotUnavailable, "an area technician does not take a place-less appointment")
	assert.Equal(t, "TECH-001", f.finalState(t, b.ID).ApptTech)
	_, err = f.uc.AssignTechnician(ctx, wb.ID, "TECH-002")
	assert.NoError(t, err, "a '*' technician does")

	_, err = f.uc.AssignTechnician(ctx, w.ID, "NOBODY")
	assert.True(t, domain.IsValidation(err))
}

// The availability re-check is made on the locked technician row: a shift removed after the
// request read the technician and before the lock refuses the assignment, with nothing recorded.
func TestAssign_AShiftEditedBeforeTheLockIsSeen(t *testing.T) {
	var f flow
	armed := false
	inner := retireOnce(t, "TECH-002", func() *usecase.Scheduling { return f.uc })
	f = newFlowWith(t, usecase.WithBeforeTechnicianLockHook(func(c context.Context, id string) {
		if armed {
			inner(c, id)
		}
	}))
	ctx := userCtx()
	a, w, err := f.uc.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), TechnicianID: "TECH-001"})
	require.NoError(t, err)
	armed = true
	events := len(f.outbox(t))

	_, err = f.uc.AssignTechnician(ctx, w.ID, "TECH-002")
	assert.ErrorIs(t, err, domain.ErrSlotUnavailable)
	assert.Equal(t, "TECH-001", f.finalState(t, a.ID).ApptTech)
	assert.Len(t, f.outbox(t), events)
}

// Reassign versus a booking of the same technician and slot, the booking first. The reassignment is
// held right after it took the work order lock (usecase.WithAfterLockHook); the booking, which does
// not take that lock, runs to completion meanwhile and gets the slot; the released reassignment is
// then refused by the partial unique index. Nothing about the appointment changes.
func TestAssignVersusBook_TheBookingFirstWinsTheSlot(t *testing.T) {
	f, g := newGatedFlow(t)
	plain := f.another()
	ctx := userCtx()
	a, w, err := plain.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), TechnicianID: "TECH-001"})
	require.NoError(t, err)

	res := make(chan error, 1)
	go func() { _, err := f.uc.AssignTechnician(ctx, w.ID, "TECH-002"); res <- err }()
	defer g.open()
	select {
	case <-g.entered:
	case err := <-res:
		t.Fatalf("the reassignment finished without reaching the lock point: %v", err)
	case <-time.After(boundedWait):
		t.Fatalf("the reassignment never reached the lock point within %s", boundedWait)
	}
	err = within(t, "the booking", func() error {
		_, _, err := plain.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), TechnicianID: "TECH-002"})
		return err
	})
	require.NoError(t, err, "the booking does not queue behind the work order lock")
	g.open()
	select {
	case err = <-res:
	case <-time.After(boundedWait):
		t.Fatalf("the reassignment did not finish within %s", boundedWait)
	}
	assert.ErrorIs(t, err, domain.ErrSlotUnavailable)

	s := f.finalState(t, a.ID)
	assert.Equal(t, "TECH-001", s.ApptTech)
	assert.Equal(t, "TECH-001", s.WOTech)
	assert.Zero(t, f.count(t, domain.EvtWorkOrderAssigned))
	assert.Zero(t, f.count(t, domain.EvtAppointmentReassigned))
	assert.Equal(t, 2, f.count(t, domain.EvtAppointmentBooked))
	f.assertSlotHeldOnce(t, "partial unique index")
}

// The same race the other way round: the booking is held right before its technician lock, the
// reassignment runs to completion and takes the slot, and the released booking is refused by the
// unique index (a 409 on the requested technician). The appointment ends on TECH-002 in both rows.
func TestAssignVersusBook_TheReassignmentFirstWinsTheSlot(t *testing.T) {
	f := newFlow(t)
	bookGate := newLockGate()
	booker := f.another(usecase.WithBeforeTechnicianLockHook(bookGate.hook))
	ctx := userCtx()
	a, w, err := f.uc.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), TechnicianID: "TECH-001"})
	require.NoError(t, err)

	res := make(chan error, 1)
	go func() {
		_, _, err := booker.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), TechnicianID: "TECH-002"})
		res <- err
	}()
	defer bookGate.open()
	select {
	case <-bookGate.entered:
	case err := <-res:
		t.Fatalf("the booking finished without reaching its technician lock: %v", err)
	case <-time.After(boundedWait):
		t.Fatalf("the booking never reached its technician lock within %s", boundedWait)
	}
	err = within(t, "the reassignment", func() error { _, err := f.uc.AssignTechnician(ctx, w.ID, "TECH-002"); return err })
	require.NoError(t, err)
	bookGate.open()
	select {
	case err = <-res:
	case <-time.After(boundedWait):
		t.Fatalf("the booking did not finish within %s", boundedWait)
	}
	assert.ErrorIs(t, err, domain.ErrSlotUnavailable)

	s := f.finalState(t, a.ID)
	assert.Equal(t, "TECH-002", s.ApptTech)
	assert.Equal(t, "TECH-002", s.WOTech)
	assert.Equal(t, 1, f.count(t, domain.EvtWorkOrderAssigned))
	assert.Equal(t, 1, f.count(t, domain.EvtAppointmentReassigned))
	assert.Equal(t, 1, f.count(t, domain.EvtAppointmentBooked), "the refused booking recorded nothing")
	f.assertSlotHeldOnce(t, "partial unique index")
}

// Unscripted: a reassignment and a booking start together on the same technician and slot, many
// rounds. Whoever the database lets in first, exactly one wins, the other is 409, and the
// technician holds the slot once; the appointment's two rows always agree.
func TestAssignVersusBook_FreeRunningNeverDoubleBooks(t *testing.T) {
	for round := 0; round < 8; round++ {
		f := newFlow(t)
		ctx := userCtx()
		a, w, err := f.uc.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), TechnicianID: "TECH-001"})
		require.NoError(t, err)
		start := make(chan struct{})
		errs := make(chan error, 2)
		go func() { <-start; _, err := f.uc.AssignTechnician(ctx, w.ID, "TECH-002"); errs <- err }()
		go func() {
			<-start
			_, _, err := f.uc.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), TechnicianID: "TECH-002"})
			errs <- err
		}()
		close(start)
		var wins, refused int
		for i := 0; i < 2; i++ {
			select {
			case err := <-errs:
				switch {
				case err == nil:
					wins++
				case errors.Is(err, domain.ErrSlotUnavailable):
					refused++
				default:
					t.Errorf("round %d: unexpected error: %v", round, err)
				}
			case <-time.After(boundedWait):
				t.Fatalf("round %d: a call did not finish within %s: deadlock", round, boundedWait)
			}
		}
		assert.Equal(t, 1, wins, "round %d", round)
		assert.Equal(t, 1, refused, "round %d", round)
		s := f.finalState(t, a.ID)
		assert.Equal(t, s.ApptTech, s.WOTech, "round %d: the rows agree", round)
		f.assertSlotHeldOnce(t, "no technician holds a slot twice")
	}
}

// Reassign versus cancel of one appointment: the reassignment holds the work order lock open, the
// cancel is watched queueing behind it (the database reports a lock wait), then both apply in that
// order: the cancelled appointment ends on the new technician, each event once. The opposite order
// (cancel first) refuses the reassignment with no trace.
func TestAssignVersusCancel_SerialiseOnTheWorkOrderLock(t *testing.T) {
	f, g := newGatedFlow(t)
	ctx := userCtx()
	a, w, err := f.uc.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), TechnicianID: "TECH-001"})
	require.NoError(t, err)

	assignErr, cancelErr := raceBlocked(t, f, g,
		func() error { _, err := f.uc.AssignTechnician(ctx, w.ID, "TECH-002"); return err },
		func() error { _, err := f.uc.Cancel(ctx, a.ID); return err },
	)
	require.NoError(t, assignErr)
	require.NoError(t, cancelErr)
	s := f.finalState(t, a.ID)
	assert.Equal(t, domain.AppointmentCancelled, s.ApptStatus)
	assert.Equal(t, domain.WorkCancelled, s.WOState)
	assert.Equal(t, "TECH-002", s.ApptTech, "the cancel applied to the reassigned appointment")
	assert.Equal(t, "TECH-002", s.WOTech)
	assert.Equal(t, 1, f.count(t, domain.EvtWorkOrderAssigned))
	assert.Equal(t, 1, f.count(t, domain.EvtAppointmentReassigned))
	assert.Equal(t, 1, f.count(t, domain.EvtAppointmentCancelled))
	assert.Equal(t, 1, f.count(t, domain.EvtWorkOrderCancelled))
	f.assertSlotHeldOnce(t, "partial unique index")

	// Cancel first: the reassignment is refused and records nothing.
	f2 := newFlow(t)
	a2, w2, err := f2.uc.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), TechnicianID: "TECH-001"})
	require.NoError(t, err)
	_, err = f2.uc.Cancel(ctx, a2.ID)
	require.NoError(t, err)
	_, err = f2.uc.AssignTechnician(ctx, w2.ID, "TECH-002")
	assert.ErrorIs(t, err, domain.ErrInvalidTransition)
	assert.Equal(t, "TECH-001", f2.finalState(t, a2.ID).ApptTech)
	assert.Zero(t, f2.count(t, domain.EvtWorkOrderAssigned))
	assert.Zero(t, f2.count(t, domain.EvtAppointmentReassigned))
}

// Reassign versus completion of one work order. The work order is inProgress, so the reassignment
// holds the lock and is refused under it, whatever arrives meanwhile; the completion is watched
// queueing behind it, then completes once. The technician never changes, no assignment event is
// recorded, and completing first refuses the reassignment the same way.
func TestAssignVersusCompletion_SerialiseOnTheWorkOrderLock(t *testing.T) {
	f, g := newGatedFlow(t)
	ctx := userCtx()
	a, w, err := f.uc.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), TechnicianID: "TECH-001"})
	require.NoError(t, err)
	slotStarted(t)
	_, err = f.uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkInProgress)
	require.NoError(t, err)

	assignErr, completeErr := raceBlocked(t, f, g,
		func() error { _, err := f.uc.AssignTechnician(ctx, w.ID, "TECH-002"); return err },
		func() error { _, err := f.uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkCompleted); return err },
	)
	assert.ErrorIs(t, assignErr, domain.ErrInvalidTransition, "a started job keeps its technician")
	require.NoError(t, completeErr)
	s := f.finalState(t, a.ID)
	assert.Equal(t, domain.WorkCompleted, s.WOState)
	assert.Equal(t, domain.AppointmentCompleted, s.ApptStatus)
	assert.Equal(t, "TECH-001", s.ApptTech)
	assert.Equal(t, "TECH-001", s.WOTech)
	assert.Equal(t, 1, f.count(t, domain.EvtWorkOrderCompleted))
	assert.Zero(t, f.count(t, domain.EvtWorkOrderAssigned))
	assert.Zero(t, f.count(t, domain.EvtAppointmentReassigned))

	// Completed first: still refused.
	_, err = f.uc.AssignTechnician(ctx, w.ID, "TECH-002")
	assert.ErrorIs(t, err, domain.ErrInvalidTransition)
	assert.Equal(t, "TECH-001", f.finalState(t, a.ID).ApptTech)
}

// Reassign versus the start of a work order (acknowledged to inProgress): the reassignment holds the
// lock and applies, the start waits behind it and then applies to the reassigned work order.
func TestAssignVersusStart_SerialiseOnTheWorkOrderLock(t *testing.T) {
	f, g := newGatedFlow(t)
	ctx := userCtx()
	a, w, err := f.uc.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), TechnicianID: "TECH-001"})
	require.NoError(t, err)

	slotStarted(t)
	assignErr, startErr := raceBlocked(t, f, g,
		func() error { _, err := f.uc.AssignTechnician(ctx, w.ID, "TECH-002"); return err },
		func() error { _, err := f.uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkInProgress); return err },
	)
	require.NoError(t, assignErr)
	require.NoError(t, startErr)
	s := f.finalState(t, a.ID)
	assert.Equal(t, domain.WorkInProgress, s.WOState)
	assert.Equal(t, "TECH-002", s.WOTech)
	assert.Equal(t, "TECH-002", s.ApptTech)
	assert.Equal(t, 1, f.count(t, domain.EvtWorkOrderAssigned))
}
