package publisher_test

import (
	"context"
	"errors"
	"strings"
	"sync"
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

// regions makes TECH-001 and TECH-002 cover Delft only and adds TECH-U, who works Monday to Friday
// 08-12 UTC in Utrecht only.
func (f flow) regions(t *testing.T) {
	t.Helper()
	ctx := userCtx()
	for _, id := range []string{"TECH-001", "TECH-002"} {
		_, err := f.uc.UpdateTechnician(ctx, domain.Technician{ID: id, Name: id, Shifts: domain.WorkWeek(8, 16), Areas: []string{"Delft"}})
		require.NoError(t, err)
	}
	_, err := f.uc.CreateTechnician(ctx, domain.Technician{ID: "TECH-U", Name: "Uta", Shifts: domain.WorkWeek(8, 12), Areas: []string{"Utrecht", "3511 AB"}})
	require.NoError(t, err)
}

func TestSearchAndBook_OnlyOfferASlotATechnicianWithAShiftAndTheAreaCanTake(t *testing.T) {
	f := newFlow(t)
	f.regions(t)
	ctx := userCtx()
	day := ports.SearchRequest{From: tue.Add(-2 * time.Hour), To: tue.Add(8 * time.Hour)} // Tue 08:00 to 18:00

	utrecht, err := f.uc.SearchTimeSlots(ctx, ports.SearchRequest{From: day.From, To: day.To, Place: domain.Place{City: "utrecht"}})
	require.NoError(t, err)
	require.Len(t, utrecht, 2, "08-10 and 10-12: the shift ends at 12")
	assert.Equal(t, tue, utrecht[1].Start)
	byPostcode, err := f.uc.SearchTimeSlots(ctx, ports.SearchRequest{From: day.From, To: day.To, Place: domain.Place{Postcode: "3511ab"}})
	require.NoError(t, err)
	assert.Len(t, byPostcode, 2)
	delft, err := f.uc.SearchTimeSlots(ctx, ports.SearchRequest{From: day.From, To: day.To, Place: domain.Place{City: "Delft"}})
	require.NoError(t, err)
	assert.Len(t, delft, 4)
	assert.Equal(t, 2, delft[0].Free)
	none, err := f.uc.SearchTimeSlots(ctx, ports.SearchRequest{From: day.From, To: day.To, Place: domain.Place{City: "Rotterdam"}})
	require.NoError(t, err)
	assert.Empty(t, none)

	// A slot outside every Utrecht shift is not bookable there, and nobody else covers Utrecht.
	late := tue.Add(4 * time.Hour)
	_, _, err = f.uc.Book(ctx, ports.BookingRequest{Start: late, End: late.Add(2 * time.Hour), Place: domain.Place{City: "Utrecht"}})
	assert.True(t, domain.IsValidation(err))

	a, _, err := f.uc.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), Place: domain.Place{City: "Utrecht"}})
	require.NoError(t, err)
	assert.Equal(t, "TECH-U", a.TechnicianID)
	_, _, err = f.uc.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), Place: domain.Place{City: "Utrecht"}})
	assert.ErrorIs(t, err, domain.ErrSlotUnavailable, "the one technician covering Utrecht is taken")
	_, _, err = f.uc.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), Place: domain.Place{City: "Delft"}, TechnicianID: "TECH-U"})
	assert.ErrorIs(t, err, domain.ErrSlotUnavailable, "TECH-U does not cover Delft")

	after, err := f.uc.SearchTimeSlots(ctx, ports.SearchRequest{From: day.From, To: day.To, Place: domain.Place{City: "Utrecht"}})
	require.NoError(t, err)
	assert.Len(t, after, 1, "the booked slot is gone from the Utrecht offer")

	// A reschedule keeps to the booking's area: Wed 08:00 is fine, Wed 12:00 is nobody's for Utrecht.
	wed8 := wed.Add(-2 * time.Hour)
	got, err := f.uc.Reschedule(ctx, a.ID, ports.RescheduleRequest{Start: wed8, End: wed8.Add(2 * time.Hour)})
	require.NoError(t, err)
	assert.Equal(t, "TECH-U", got.TechnicianID)
	_, err = f.uc.Reschedule(ctx, a.ID, ports.RescheduleRequest{Start: wed.Add(2 * time.Hour), End: wed.Add(4 * time.Hour)})
	assert.True(t, domain.IsValidation(err))

	// Changing the shifts changes what is offered from then on.
	_, err = f.uc.UpdateTechnician(ctx, domain.Technician{ID: "TECH-U", Name: "Uta", Shifts: nil, Areas: []string{"utrecht"}})
	require.NoError(t, err)
	gone, err := f.uc.SearchTimeSlots(ctx, ports.SearchRequest{From: day.From, To: day.To, Place: domain.Place{City: "Utrecht"}})
	require.NoError(t, err)
	assert.Empty(t, gone)
	assert.Equal(t, 1, f.count(t, domain.EvtAppointmentBooked), "the refused bookings recorded nothing")
	assert.Equal(t, 1, f.count(t, domain.EvtAppointmentRescheduled), "the refused reschedule recorded nothing")
}

// Concurrent bookings of a slot only one technician can take: exactly one wins whatever the number
// of racers, the others are refused, and the technician holds the slot once.
func TestConcurrentBookings_InAnAreaOneTechnicianCoversAdmitExactlyOne(t *testing.T) {
	f := newFlow(t)
	f.regions(t)
	const racers = 8
	errs := make(chan error, racers)
	start := make(chan struct{})
	for i := 0; i < racers; i++ {
		go func() {
			<-start
			_, _, err := f.uc.Book(userCtx(), ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), Place: domain.Place{City: "Utrecht"}})
			errs <- err
		}()
	}
	close(start)
	wins, refused := 0, 0
	for i := 0; i < racers; i++ {
		var err error
		select {
		case err = <-errs:
		case <-time.After(30 * time.Second):
			t.Fatalf("timed out waiting for racer %d of %d to finish", i+1, racers)
		}
		switch {
		case err == nil:
			wins++
		case errors.Is(err, domain.ErrSlotUnavailable):
			refused++
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	assert.Equal(t, 1, wins)
	assert.Equal(t, racers-1, refused)
	f.assertSlotHeldOnce(t, "TECH-U holds the slot once")
}

// newFlowWith is newFlow with extra use case options.
func newFlowWith(t *testing.T, opts ...usecase.Option) flow {
	t.Helper()
	db := newDB(t)
	opts = append([]usecase.Option{usecase.WithClock(func() time.Time { return now }), usecase.WithLocalCrew()}, opts...)
	uc := usecase.New(repository.NewRepo(db), repository.NewTransactionManager(db), publisher.NewOutboxPublisher(), standin.New(repository.NewRepo(db)), opts...)
	return flow{db: db, uc: uc}
}

// retireOnce returns a hook that, the first time technician id is about to be locked, removes the
// technician's shifts in a separate committed transaction: the edit lands after the availability
// read and before the insert, deterministically.
func retireOnce(t *testing.T, id string, uc func() *usecase.Scheduling) func(context.Context, string) {
	var once sync.Once
	return func(_ context.Context, locking string) {
		if locking != id {
			return
		}
		once.Do(func() {
			_, err := uc().UpdateTechnician(userCtx(), domain.Technician{ID: id, Name: id, Areas: []string{domain.AnyArea}})
			require.NoError(t, err)
		})
	}
}

// A shift removed after the candidates were read and before the insert: the booking is refused
// (409) for a requested technician, and goes to the next technician otherwise; nothing is recorded
// for the refused attempt.
func TestBook_AShiftEditedBeforeTheInsertIsSeen(t *testing.T) {
	var f flow
	hook := retireOnce(t, "TECH-001", func() *usecase.Scheduling { return f.uc })
	f = newFlowWith(t, usecase.WithBeforeTechnicianLockHook(hook))
	ctx := userCtx()

	_, _, err := f.uc.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), TechnicianID: "TECH-001"})
	assert.ErrorIs(t, err, domain.ErrSlotUnavailable)
	assert.Zero(t, f.count(t, domain.EvtAppointmentBooked))

	// The edit is committed: the next candidate takes a fresh booking; the retired one is not offered.
	a, _, err := f.uc.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour)})
	require.NoError(t, err)
	assert.Equal(t, "TECH-002", a.TechnicianID)
}

func TestBook_AShiftEditedBeforeTheInsertMovesToTheNextTechnician(t *testing.T) {
	var f flow
	hook := retireOnce(t, "TECH-001", func() *usecase.Scheduling { return f.uc })
	f = newFlowWith(t, usecase.WithBeforeTechnicianLockHook(hook))

	a, _, err := f.uc.Book(userCtx(), ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour)})
	require.NoError(t, err)
	assert.Equal(t, "TECH-002", a.TechnicianID, "TECH-001 was first in line but lost the shift after the read")
	assert.Equal(t, 1, f.count(t, domain.EvtAppointmentBooked))
	f.assertSlotHeldOnce(t, "TECH-002 holds the slot once")
}

func TestReschedule_AShiftEditedBeforeTheMoveIsSeen(t *testing.T) {
	ctx := userCtx()
	for _, requested := range []string{"TECH-001", ""} {
		t.Run("requested="+requested, func(t *testing.T) {
			var f flow
			armed := false
			inner := retireOnce(t, "TECH-001", func() *usecase.Scheduling { return f.uc })
			f = newFlowWith(t, usecase.WithBeforeTechnicianLockHook(func(c context.Context, id string) {
				if armed {
					inner(c, id)
				}
			}))
			a, _, err := f.uc.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), TechnicianID: "TECH-001"})
			require.NoError(t, err)
			armed = true

			got, err := f.uc.Reschedule(ctx, a.ID, ports.RescheduleRequest{Start: wed, End: wed.Add(2 * time.Hour), TechnicianID: requested})
			if requested != "" {
				assert.ErrorIs(t, err, domain.ErrSlotUnavailable)
				assert.Equal(t, tue, f.finalState(t, a.ID).ApptStart, "the refused move left the slot")
				assert.Zero(t, f.count(t, domain.EvtAppointmentRescheduled))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "TECH-002", got.TechnicianID, "the current technician lost the shift: the visit goes to the next one")
			s := f.finalState(t, a.ID)
			assert.Equal(t, s.ApptTech, s.WOTech)
			assert.Equal(t, 1, f.count(t, domain.EvtAppointmentRescheduled))
			f.assertSlotHeldOnce(t, "partial unique index")
		})
	}
}

// A shift edit that is still in flight (technician row locked FOR UPDATE, not committed) holds a
// booking back until it commits, and the booking then sees the committed edit. Deterministic: the
// booking is shown waiting on the edit's row lock (pg_locks), not given a fixed time to leak.
func TestBook_WaitsForAnOpenShiftEditAndSeesIt(t *testing.T) {
	f := newFlow(t)
	repo := repository.NewRepo(f.db)
	tm := repository.NewTransactionManager(f.db)
	editing, commit := make(chan struct{}), make(chan struct{})
	edited := make(chan error, 1)
	go func() {
		edited <- tm.Run(userCtx(), func(ctx context.Context) error {
			if err := repo.UpdateTechnician(ctx, &domain.Technician{ID: "TECH-001", Name: "TECH-001", Areas: []string{domain.AnyArea}}); err != nil {
				return err
			}
			close(editing)
			<-commit
			return nil
		})
	}()
	select {
	case <-editing:
	case err := <-edited:
		t.Fatalf("the edit finished before it was held open: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("the edit never started")
	}
	defer func() {
		select {
		case <-commit:
		default:
			close(commit)
		}
	}()

	booked := make(chan error, 1)
	go func() {
		_, _, err := f.uc.Book(userCtx(), ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), TechnicianID: "TECH-001"})
		booked <- err
	}()
	// The booking is queued behind the open edit when the database reports it waiting for a row lock.
	f.awaitLockWaiter(t, "the booking", booked)
	// It waits at its own FOR SHARE read of the technician, before any insert: that read is the
	// guard (the insert's foreign key check would queue on the row too, but only after the booking
	// had read the shifts without the lock, which a real workforce system would not re-check).
	var shareReads int
	for _, q := range f.waitingQueries(t) {
		if strings.Contains(q, `"technicians"`) && strings.Contains(q, "FOR SHARE") {
			shareReads++
		}
	}
	assert.Equal(t, 1, shareReads, "the booking waits on the technician read taken FOR SHARE")
	close(commit)
	select {
	case err := <-edited:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("the shift edit did not commit")
	}
	select {
	case err := <-booked:
		assert.ErrorIs(t, err, domain.ErrSlotUnavailable, "the edit removed the shift: the booking sees it")
	case <-time.After(30 * time.Second):
		t.Fatal("the booking did not finish: deadlock")
	}
	assert.Zero(t, f.count(t, domain.EvtAppointmentBooked))
}
