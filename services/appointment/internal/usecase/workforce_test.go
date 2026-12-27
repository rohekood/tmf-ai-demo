package usecase_test

import (
	"context"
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
