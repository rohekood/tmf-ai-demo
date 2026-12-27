package domain_test

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/appointment/internal/core/domain"
)

var t0 = time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC) // a Monday

func TestValidationError(t *testing.T) {
	err := domain.Invalid("field %s is bad", "x")
	assert.True(t, domain.IsValidation(err))
	assert.Equal(t, "field x is bad", err.Error())
	assert.True(t, domain.IsValidation(errors.Join(errors.New("x"), err)))
	assert.False(t, domain.IsValidation(domain.ErrNotFound))
}

func TestTransition(t *testing.T) {
	later := t0.Add(time.Hour)
	ack := domain.WorkOrder{State: domain.WorkAcknowledged, ScheduledStart: t0, ScheduledEnd: t0.Add(2 * time.Hour)}

	prog, changed, err := ack.Transition(domain.WorkInProgress, later)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, domain.WorkInProgress, prog.State)
	assert.Nil(t, prog.CompletedAt)
	assert.Equal(t, later, prog.UpdatedAt)

	_, changed, err = prog.Transition(domain.WorkInProgress, later)
	require.NoError(t, err)
	assert.False(t, changed, "a repeat is a no-op")

	_, changed, err = ack.Transition(domain.WorkCompleted, later)
	assert.ErrorIs(t, err, domain.ErrInvalidTransition, "an unstarted work order cannot be completed")
	assert.Contains(t, err.Error(), "must be inProgress")
	assert.False(t, changed)

	done, changed, err := prog.Transition(domain.WorkCompleted, later)
	require.NoError(t, err)
	assert.True(t, changed, "inProgress may complete once the slot has started")
	require.NotNil(t, done.CompletedAt)
	assert.Equal(t, later, *done.CompletedAt)

	again, changed, err := done.Transition(domain.WorkCompleted, later.Add(time.Hour))
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, later, *again.CompletedAt, "the completion time is not moved by a repeat")

	_, _, err = done.Transition(domain.WorkInProgress, later)
	assert.ErrorIs(t, err, domain.ErrInvalidTransition)

	_, _, err = ack.Transition("cancelled", later)
	assert.True(t, domain.IsValidation(err), "cancelling goes through the appointment, not the work order PATCH")
	cancelled, _, _ := ack.Cancel(later)
	_, _, err = cancelled.Transition(domain.WorkInProgress, later)
	assert.ErrorIs(t, err, domain.ErrInvalidTransition, "a cancelled work order cannot be started")
	assert.Contains(t, err.Error(), "cancelled work order")
	_, _, err = ack.Transition(domain.WorkAcknowledged, later)
	assert.True(t, domain.IsValidation(err))
}

// A visit cannot start or end before the slot it was booked for starts; from the first instant of
// the slot it can, and a repeat of a finished step stays a no-op whatever the clock says.
func TestTransition_NotBeforeTheSlotStarts(t *testing.T) {
	slotStart := t0.Add(24 * time.Hour)
	ack := domain.WorkOrder{State: domain.WorkAcknowledged, ScheduledStart: slotStart, ScheduledEnd: slotStart.Add(2 * time.Hour)}
	early := slotStart.Add(-time.Nanosecond)

	_, changed, err := ack.Transition(domain.WorkInProgress, early)
	require.ErrorIs(t, err, domain.ErrInvalidTransition)
	assert.Contains(t, err.Error(), "cannot be inProgress before its slot starts at 2026-12-29T09:00:00Z")
	assert.False(t, changed)

	started := ack
	started.State = domain.WorkInProgress
	_, changed, err = started.Transition(domain.WorkCompleted, early)
	require.ErrorIs(t, err, domain.ErrInvalidTransition)
	assert.Contains(t, err.Error(), "cannot be completed before its slot starts")
	assert.False(t, changed)

	prog, changed, err := ack.Transition(domain.WorkInProgress, slotStart)
	require.NoError(t, err, "the first instant of the slot is allowed")
	assert.True(t, changed)
	done, changed, err := prog.Transition(domain.WorkCompleted, slotStart)
	require.NoError(t, err)
	assert.True(t, changed)

	_, changed, err = done.Transition(domain.WorkCompleted, early)
	require.NoError(t, err, "a repeat is a no-op, not an early completion")
	assert.False(t, changed)
	_, changed, err = ack.Transition(domain.WorkAcknowledged, early)
	assert.True(t, domain.IsValidation(err))
	assert.False(t, changed)
}

func TestCalendar_Slots(t *testing.T) {
	cal := domain.DefaultCalendar()
	now := t0 // Monday 09:00: the 08:00-10:00 slot has started

	week := cal.Slots(now, now.AddDate(0, 0, 7), now)
	// Mon: 10-12, 12-14, 14-16 left (3), Tue-Fri 4 each (16), the weekend none, the next Monday 08-10 ends after 09:00.
	assert.Len(t, week, 3+16)
	assert.Equal(t, domain.Slot{Start: t0.Add(time.Hour), End: t0.Add(3 * time.Hour)}, week[0])
	for _, s := range week {
		assert.NotEqual(t, time.Saturday, s.Start.Weekday())
		assert.NotEqual(t, time.Sunday, s.Start.Weekday())
		assert.Equal(t, 2*time.Hour, s.End.Sub(s.Start))
	}

	assert.Empty(t, cal.Slots(now.AddDate(0, 0, 5), now.AddDate(0, 0, 6), now), "a Saturday has no slots")

	beyond := cal.Slots(now, now.AddDate(0, 0, 60), now)
	assert.Len(t, beyond, 10*4-1, "the horizon of 14 days caps the range: 10 weekdays, minus the started slot")
	assert.Equal(t, now.AddDate(0, 0, 14), cal.Horizon(now))

	past := cal.Slots(now.AddDate(0, 0, -30), now.AddDate(0, 0, 1), now)
	assert.Equal(t, week[0], past[0], "a range in the past starts at now")
}

func TestCalendar_Offers(t *testing.T) {
	cal := domain.DefaultCalendar()
	start := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)

	assert.True(t, cal.Offers(start, start.Add(2*time.Hour), t0))
	assert.False(t, cal.Offers(start.Add(30*time.Minute), start.Add(2*time.Hour+30*time.Minute), t0), "off the grid")
	assert.False(t, cal.Offers(start, start.Add(3*time.Hour), t0), "wrong length")
	assert.False(t, cal.Offers(t0.Add(-24*time.Hour), t0.Add(-22*time.Hour), t0), "in the past")
	sat := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	assert.False(t, cal.Offers(sat, sat.Add(2*time.Hour), t0))
	far := t0.AddDate(0, 1, 0)
	assert.False(t, cal.Offers(far, far.Add(2*time.Hour), t0), "beyond the horizon")
}

func TestWorkOrder_Cancel(t *testing.T) {
	later := t0.Add(time.Hour)
	for _, state := range []string{domain.WorkAcknowledged, domain.WorkInProgress} {
		got, changed, err := domain.WorkOrder{State: state}.Cancel(later)
		require.NoError(t, err, state)
		assert.True(t, changed, state)
		assert.Equal(t, domain.WorkCancelled, got.State)
		assert.Equal(t, later, got.UpdatedAt)
	}
	got, changed, err := domain.WorkOrder{State: domain.WorkCancelled}.Cancel(later)
	require.NoError(t, err)
	assert.False(t, changed, "cancelling twice is a no-op")
	assert.Equal(t, domain.WorkCancelled, got.State)

	_, changed, err = domain.WorkOrder{State: domain.WorkCompleted}.Cancel(later)
	assert.ErrorIs(t, err, domain.ErrInvalidTransition)
	assert.False(t, changed)
}

func TestWorkOrder_Reschedule(t *testing.T) {
	later := t0.Add(time.Hour)
	start := t0.Add(24 * time.Hour)
	w, err := domain.WorkOrder{State: domain.WorkAcknowledged, TechnicianID: "TECH-001"}.
		Reschedule("TECH-002", start, start.Add(2*time.Hour), later)
	require.NoError(t, err)
	assert.Equal(t, "TECH-002", w.TechnicianID)
	assert.Equal(t, start, w.ScheduledStart)
	assert.Equal(t, start.Add(2*time.Hour), w.ScheduledEnd)
	assert.Equal(t, later, w.UpdatedAt)
	assert.Equal(t, domain.WorkAcknowledged, w.State)

	for _, state := range []string{domain.WorkInProgress, domain.WorkCompleted, domain.WorkCancelled} {
		_, err = domain.WorkOrder{State: state}.Reschedule("TECH-001", start, start, later)
		assert.ErrorIs(t, err, domain.ErrInvalidTransition, state)
	}
}

func TestWorkOrder_Assign(t *testing.T) {
	later := t0.Add(time.Hour)
	got, err := domain.WorkOrder{State: domain.WorkAcknowledged, TechnicianID: "TECH-001"}.Assign("TECH-002", later)
	require.NoError(t, err)
	assert.Equal(t, "TECH-002", got.TechnicianID)
	assert.Equal(t, later, got.UpdatedAt)
	assert.Equal(t, domain.WorkAcknowledged, got.State)

	for _, state := range []string{domain.WorkInProgress, domain.WorkCompleted, domain.WorkCancelled} {
		w := domain.WorkOrder{State: state, TechnicianID: "TECH-001"}
		got, err := w.Assign("TECH-002", later)
		assert.ErrorIs(t, err, domain.ErrInvalidTransition, state)
		assert.Equal(t, w, got, "a refused assignment changes nothing")
	}
}
