package publisher_test

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/appointment/internal/core/domain"
	"tmf/services/appointment/internal/core/ports"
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
		switch err := <-errs; {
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
