package usecase_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/appointment/internal/core/domain"
	"tmf/services/appointment/internal/core/ports"
	"tmf/services/appointment/internal/usecase"
)

// twoRegions: TECH-001 works Monday to Friday 08-12 in Utrecht (or postcode 3511) only; TECH-002
// works Wednesday 12-16 in Delft only.
func twoRegions(repo *fakeRepo) {
	repo.techs = []domain.Technician{
		{ID: "TECH-001", Shifts: domain.WorkWeek(8, 12), Areas: []string{"utrecht", "3511"}},
		{ID: "TECH-002", Shifts: []domain.Shift{{Weekday: time.Wednesday, Start: 12 * 60, End: 16 * 60}}, Areas: []string{"delft"}},
	}
}

func TestSearchTimeSlots_OffersOnlyShiftSlotsInTheAreaOfATechnician(t *testing.T) {
	uc, repo, _, _ := setup()
	twoRegions(repo)
	ctx := context.Background()
	wed := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
	r := ports.SearchRequest{From: tue10.Truncate(24 * time.Hour), To: wed.Add(24 * time.Hour)}

	r.Place = domain.Place{City: "Utrecht"}
	got, err := uc.SearchTimeSlots(ctx, r)
	require.NoError(t, err)
	// Utrecht is TECH-001's, 08-12 on weekdays: two slots on each of Tuesday and Wednesday.
	var starts []string
	for _, s := range got {
		starts = append(starts, s.Start.Format("Mon 15:04"))
		assert.Equal(t, 1, s.Free)
	}
	assert.Equal(t, []string{"Tue 08:00", "Tue 10:00", "Wed 08:00", "Wed 10:00"}, starts)

	r.Place = domain.Place{City: "Delft"}
	got, err = uc.SearchTimeSlots(ctx, r)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, "Wed 12:00", got[0].Start.Format("Mon 15:04"))
	assert.Equal(t, "Wed 14:00", got[1].Start.Format("Mon 15:04"))

	r.Place = domain.Place{City: "Rotterdam", Postcode: "9999"}
	got, err = uc.SearchTimeSlots(ctx, r)
	require.NoError(t, err)
	assert.Empty(t, got, "nobody covers the place")

	r.Place = domain.Place{Postcode: "3511"}
	got, err = uc.SearchTimeSlots(ctx, r)
	require.NoError(t, err)
	assert.Len(t, got, 4, "a postcode matches like a city")

	r.Place = domain.Place{}
	got, err = uc.SearchTimeSlots(ctx, r)
	require.NoError(t, err)
	assert.Empty(t, got, "no place: area-only technicians are never offered")

	repo.techs = append(repo.techs, domain.Technician{ID: "TECH-003", Shifts: domain.WorkWeek(8, 10), Areas: []string{"delft", domain.AnyArea}})
	got, err = uc.SearchTimeSlots(ctx, r)
	require.NoError(t, err)
	require.Len(t, got, 2, "no place: only the technician covering '*' counts, on their own shifts")
	assert.Equal(t, 1, got[0].Free)
	repo.techs = repo.techs[:2]

	repo.booked = []domain.BookedSlot{{Start: time.Date(2026, 12, 29, 8, 0, 0, 0, time.UTC), TechnicianID: "TECH-001"},
		{Start: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC), TechnicianID: "TECH-002"}}
	r.Place = domain.Place{City: "Utrecht"}
	got, err = uc.SearchTimeSlots(ctx, r)
	require.NoError(t, err)
	assert.Len(t, got, 3, "a booking of the technician takes the slot; one of another technician does not")

	r.Place = domain.Place{City: strings.Repeat("c", 65)}
	_, err = uc.SearchTimeSlots(ctx, r)
	assert.True(t, domain.IsValidation(err))
}

func TestBook_UsesTheShiftsAndAreas(t *testing.T) {
	ctx := context.Background()
	wed12 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	req := ports.BookingRequest{Start: wed12, End: wed12.Add(2 * time.Hour), Place: domain.Place{City: " Delft "}}

	uc, repo, _, _ := setup()
	twoRegions(repo)
	a, _, err := uc.Book(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, "TECH-002", a.TechnicianID, "the only technician on shift there and covering Delft")
	assert.Equal(t, domain.Place{City: "Delft"}, a.Place, "the place is stored trimmed")

	t.Run("nobody covers the place", func(t *testing.T) {
		uc, repo, _, _ := setup()
		twoRegions(repo)
		r := req
		r.Place = domain.Place{City: "Utrecht"}
		_, _, err := uc.Book(ctx, r)
		assert.True(t, domain.IsValidation(err), "not an offered slot")
		assert.Empty(t, repo.created)
	})
	t.Run("a requested technician who cannot take it is a conflict", func(t *testing.T) {
		uc, repo, _, _ := setup()
		twoRegions(repo)
		r := req
		r.TechnicianID = "TECH-001"
		_, _, err := uc.Book(ctx, r)
		assert.ErrorIs(t, err, domain.ErrSlotUnavailable)
		assert.Empty(t, repo.created)
	})
	t.Run("an over-long place", func(t *testing.T) {
		uc, _, _, _ := setup()
		r := req
		r.Place = domain.Place{Postcode: strings.Repeat("1", 65)}
		_, _, err := uc.Book(ctx, r)
		assert.True(t, domain.IsValidation(err))
	})
}

func TestReschedule_StaysWithinTheShiftsAndAreaOfTheBooking(t *testing.T) {
	ctx := context.Background()
	uc, repo, _, _ := setup()
	twoRegions(repo)
	tue8 := time.Date(2026, 12, 29, 8, 0, 0, 0, time.UTC)
	a, _, err := uc.Book(ctx, ports.BookingRequest{Start: tue8, End: tue8.Add(2 * time.Hour), Place: domain.Place{City: "Utrecht"}})
	require.NoError(t, err)
	require.Equal(t, "TECH-001", a.TechnicianID)

	// Wednesday 12-14 is only TECH-002's shift, in Delft: nobody can take an Utrecht job there.
	wed12 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	_, err = uc.Reschedule(ctx, a.ID, ports.RescheduleRequest{Start: wed12, End: wed12.Add(2 * time.Hour)})
	assert.True(t, domain.IsValidation(err))

	_, err = uc.Reschedule(ctx, a.ID, ports.RescheduleRequest{Start: wed12, End: wed12.Add(2 * time.Hour), TechnicianID: "TECH-002"})
	assert.ErrorIs(t, err, domain.ErrSlotUnavailable, "a requested technician must cover the booking's area too")

	wed8 := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	got, err := uc.Reschedule(ctx, a.ID, ports.RescheduleRequest{Start: wed8, End: wed8.Add(2 * time.Hour)})
	require.NoError(t, err)
	assert.Equal(t, "TECH-001", got.TechnicianID)
}

func TestTechnicianAdmin(t *testing.T) {
	ctx := context.Background()
	uc, repo, _, tm := setup()
	in := domain.Technician{ID: "TECH-7", Name: " Ann ", Shifts: domain.WorkWeek(8, 16), Areas: []string{"Utrecht"}}

	created, err := uc.CreateTechnician(ctx, in)
	require.NoError(t, err)
	assert.Equal(t, "Ann", created.Name)
	assert.Equal(t, []string{"utrecht"}, created.Areas)
	assert.Equal(t, 1, tm.runs)

	updated, err := uc.UpdateTechnician(ctx, in)
	require.NoError(t, err)
	assert.Equal(t, "TECH-7", updated.ID)
	assert.Len(t, repo.saved, 2)

	list, err := uc.ListTechnicians(ctx)
	require.NoError(t, err)
	assert.Len(t, list, 2)
	one, err := uc.GetTechnician(ctx, "TECH-001")
	require.NoError(t, err)
	assert.Equal(t, "TECH-001", one.ID)

	bad := domain.Technician{ID: "no good"}
	_, err = uc.CreateTechnician(ctx, bad)
	assert.True(t, domain.IsValidation(err))
	_, err = uc.UpdateTechnician(ctx, bad)
	assert.True(t, domain.IsValidation(err))

	repo.fail["CreateTechnician"] = errBoom
	_, err = uc.CreateTechnician(ctx, in)
	assert.ErrorIs(t, err, errBoom)
	repo.fail["UpdateTechnician"] = errBoom
	_, err = uc.UpdateTechnician(ctx, in)
	assert.ErrorIs(t, err, errBoom)
}

// A request that names no place cannot skip coverage: only a technician covering '*' takes it.
func TestPlacelessRequests_OnlyTechniciansCoveringEverywhere(t *testing.T) {
	ctx := context.Background()
	tue8 := time.Date(2026, 12, 29, 8, 0, 0, 0, time.UTC)
	req := ports.BookingRequest{Start: tue8, End: tue8.Add(2 * time.Hour)}
	withAny := func(repo *fakeRepo) {
		twoRegions(repo)
		repo.techs = append(repo.techs, domain.Technician{ID: "TECH-003", Shifts: domain.WorkWeek(8, 12), Areas: []string{"delft", domain.AnyArea}})
	}

	t.Run("book goes to the technician covering everywhere", func(t *testing.T) {
		uc, repo, _, _ := setup()
		withAny(repo)
		a, _, err := uc.Book(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, "TECH-003", a.TechnicianID, "TECH-001 is on shift but only covers Utrecht")
		assert.True(t, a.Place.IsZero())
	})
	t.Run("nobody covers everywhere: not an offered slot", func(t *testing.T) {
		uc, repo, _, _ := setup()
		twoRegions(repo)
		_, _, err := uc.Book(ctx, req)
		assert.True(t, domain.IsValidation(err))
		assert.Empty(t, repo.created)
	})
	t.Run("a requested area-only technician is a conflict", func(t *testing.T) {
		uc, repo, _, _ := setup()
		withAny(repo)
		r := req
		r.TechnicianID = "TECH-001"
		_, _, err := uc.Book(ctx, r)
		assert.ErrorIs(t, err, domain.ErrSlotUnavailable)
		assert.Empty(t, repo.created)
	})
	t.Run("reschedule of a place-less appointment", func(t *testing.T) {
		uc, repo, _, _ := setup()
		withAny(repo)
		a, _, err := uc.Book(ctx, req)
		require.NoError(t, err)
		wed8 := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
		move := ports.RescheduleRequest{Start: wed8, End: wed8.Add(2 * time.Hour)}

		move.TechnicianID = "TECH-001"
		_, err = uc.Reschedule(ctx, a.ID, move)
		assert.ErrorIs(t, err, domain.ErrSlotUnavailable, "area-only technician, no place")

		move.TechnicianID = ""
		got, err := uc.Reschedule(ctx, a.ID, move)
		require.NoError(t, err)
		assert.Equal(t, "TECH-003", got.TechnicianID, "the only technician covering everywhere keeps the visit")
	})
}

// A shift or area edit between the availability read and the insert is seen: the booking locks the
// technician row and re-checks on it.
func TestBook_RechecksTheLockedTechnician(t *testing.T) {
	ctx := context.Background()
	tue8 := time.Date(2026, 12, 29, 8, 0, 0, 0, time.UTC)
	req := ports.BookingRequest{Start: tue8, End: tue8.Add(2 * time.Hour)}
	retire := func(repo *fakeRepo, id string) func(context.Context, string) {
		return func(_ context.Context, locking string) {
			if locking != id {
				return
			}
			for i := range repo.techs {
				if repo.techs[i].ID == id {
					repo.techs[i].Shifts = nil
				}
			}
		}
	}

	t.Run("the next candidate takes it", func(t *testing.T) {
		repo, ev := newRepo(), &fakeEvents{fail: map[string]error{}}
		uc := usecase.New(repo, &fakeTM{}, ev, repo.wfm, usecase.WithClock(func() time.Time { return now }),
			usecase.WithBeforeTechnicianLockHook(retire(repo, "TECH-001")))
		a, _, err := uc.Book(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, "TECH-002", a.TechnicianID)
		assert.Equal(t, []string{"TECH-001", "TECH-002"}, repo.locks)
		assert.Len(t, repo.created, 1)
	})
	t.Run("a requested technician is a conflict", func(t *testing.T) {
		repo, ev := newRepo(), &fakeEvents{fail: map[string]error{}}
		uc := usecase.New(repo, &fakeTM{}, ev, repo.wfm, usecase.WithClock(func() time.Time { return now }),
			usecase.WithBeforeTechnicianLockHook(retire(repo, "TECH-001")))
		r := req
		r.TechnicianID = "TECH-001"
		_, _, err := uc.Book(ctx, r)
		assert.ErrorIs(t, err, domain.ErrSlotUnavailable)
		assert.Empty(t, repo.created)
	})
	t.Run("a lock failure is returned", func(t *testing.T) {
		uc, repo, _, _ := setup()
		repo.fail["LockTechnicianShared"] = errBoom
		_, _, err := uc.Book(ctx, req)
		assert.ErrorIs(t, err, errBoom)
		assert.Empty(t, repo.created)
	})
}

func TestReschedule_RechecksTheLockedTechnician(t *testing.T) {
	ctx := context.Background()
	tue8 := time.Date(2026, 12, 29, 8, 0, 0, 0, time.UTC)
	wed8 := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	repo, ev := newRepo(), &fakeEvents{fail: map[string]error{}}
	edit := false
	uc := usecase.New(repo, &fakeTM{}, ev, repo.wfm, usecase.WithClock(func() time.Time { return now }),
		usecase.WithBeforeTechnicianLockHook(func(context.Context, string) {
			if edit {
				for i := range repo.techs {
					if repo.techs[i].ID == "TECH-001" {
						repo.techs[i].Areas = []string{"elsewhere"}
					}
				}
			}
		}))
	a, _, err := uc.Book(ctx, ports.BookingRequest{Start: tue8, End: tue8.Add(2 * time.Hour), TechnicianID: "TECH-001", Place: domain.Place{City: "Utrecht"}})
	require.NoError(t, err)
	for i := range repo.techs {
		repo.techs[i].Areas = []string{"utrecht"}
	}
	edit = true

	got, err := uc.Reschedule(ctx, a.ID, ports.RescheduleRequest{Start: wed8, End: wed8.Add(2 * time.Hour)})
	require.NoError(t, err)
	assert.Equal(t, "TECH-002", got.TechnicianID, "TECH-001 lost the area after the read: the next candidate")

	// A requested technician who loses the area meanwhile is a conflict.
	edit = false
	for i := range repo.techs {
		repo.techs[i].Areas = []string{"utrecht"}
	}
	edit = true
	_, err = uc.Reschedule(ctx, a.ID, ports.RescheduleRequest{Start: tue8, End: tue8.Add(2 * time.Hour), TechnicianID: "TECH-001"})
	assert.ErrorIs(t, err, domain.ErrSlotUnavailable)
}
