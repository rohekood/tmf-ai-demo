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
	ack := domain.WorkOrder{State: domain.WorkAcknowledged}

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
	assert.True(t, changed, "inProgress may complete, at any time: there is no not-before-slot-start rule")
	require.NotNil(t, done.CompletedAt)
	assert.Equal(t, later, *done.CompletedAt)

	again, changed, err := done.Transition(domain.WorkCompleted, later.Add(time.Hour))
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, later, *again.CompletedAt, "the completion time is not moved by a repeat")

	_, _, err = done.Transition(domain.WorkInProgress, later)
	assert.ErrorIs(t, err, domain.ErrInvalidTransition)

	_, _, err = ack.Transition("cancelled", later)
	assert.True(t, domain.IsValidation(err))
	_, _, err = ack.Transition(domain.WorkAcknowledged, later)
	assert.True(t, domain.IsValidation(err))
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
