package domain_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/appointment/internal/core/domain"
)

func at(day, hour int) domain.Slot {
	start := time.Date(2026, 12, day, hour, 0, 0, 0, time.UTC) // 28 Dec 2026 is a Monday
	return domain.Slot{Start: start, End: start.Add(2 * time.Hour)}
}

func TestParseClock(t *testing.T) {
	for in, want := range map[string]int{"00:00": 0, "08:30": 510, "23:59": 1439, "24:00": 1440} {
		got, err := domain.ParseClock(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
		assert.Equal(t, in, domain.FormatClock(got))
	}
	for _, in := range []string{"", "8:00", "08:0", "08-00", "ab:cd", "24:01", "25:00", "08:60", "+8:00"} {
		_, err := domain.ParseClock(in)
		assert.True(t, domain.IsValidation(err), in)
	}
}

func TestNormalizeShifts(t *testing.T) {
	got, err := domain.NormalizeShifts([]domain.Shift{
		{Weekday: time.Tuesday, Start: 600, End: 720},
		{Weekday: time.Monday, Start: 600, End: 720},
		{Weekday: time.Monday, Start: 480, End: 600}, // touches the previous: merged
		{Weekday: time.Monday, Start: 700, End: 900}, // overlaps: merged
		{Weekday: time.Monday, Start: 1000, End: 1100},
	})
	require.NoError(t, err)
	assert.Equal(t, []domain.Shift{
		{Weekday: time.Monday, Start: 480, End: 900},
		{Weekday: time.Monday, Start: 1000, End: 1100},
		{Weekday: time.Tuesday, Start: 600, End: 720},
	}, got)

	empty, err := domain.NormalizeShifts(nil)
	require.NoError(t, err)
	assert.NotNil(t, empty)

	for name, bad := range map[string]domain.Shift{
		"day too small": {Weekday: -1, Start: 0, End: 60}, "day too large": {Weekday: 7, Start: 0, End: 60},
		"negative start": {Start: -1, End: 60}, "past midnight": {Start: 0, End: 1441}, "empty": {Start: 60, End: 60}, "reversed": {Start: 90, End: 60},
	} {
		_, err := domain.NormalizeShifts([]domain.Shift{bad})
		assert.True(t, domain.IsValidation(err), name)
	}
}

func TestNormalizeAreasAndKeys(t *testing.T) {
	got, err := domain.NormalizeAreas([]string{" Den Haag ", "1011 AB", "denhaag", "*"})
	require.NoError(t, err)
	assert.Equal(t, []string{"*", "1011ab", "denhaag"}, got)

	for _, bad := range [][]string{{""}, {"   "}, {strings.Repeat("x", 65)}} {
		_, err := domain.NormalizeAreas(bad)
		assert.True(t, domain.IsValidation(err))
	}
	assert.Equal(t, "1011ab", domain.AreaKey(" 1011\tAB "))
}

func TestPlace(t *testing.T) {
	assert.True(t, domain.Place{}.IsZero())
	assert.True(t, domain.Place{City: "  ", Postcode: " "}.IsZero())
	assert.False(t, domain.Place{City: "Utrecht"}.IsZero())
	assert.False(t, domain.Place{Postcode: "3511"}.IsZero())
	assert.NoError(t, domain.Place{City: "Utrecht", Postcode: "3511 AB"}.Validate())
	assert.True(t, domain.IsValidation(domain.Place{City: strings.Repeat("c", 65)}.Validate()))
	assert.True(t, domain.IsValidation(domain.Place{Postcode: strings.Repeat("1", 65)}.Validate()))
}

func TestTechnicianAvailability(t *testing.T) {
	tech := domain.Technician{
		ID: "T", Shifts: []domain.Shift{{Weekday: time.Monday, Start: 8 * 60, End: 12 * 60}, {Weekday: time.Tuesday, Start: 8 * 60, End: 16 * 60}},
		Areas: []string{"utrecht", "1011ab"},
	}
	assert.True(t, tech.OnShift(at(28, 8)), "Monday 08-10")
	assert.True(t, tech.OnShift(at(28, 10)), "Monday 10-12: ends exactly at the shift end")
	assert.False(t, tech.OnShift(at(28, 12)), "Monday 12-14: after the shift")
	assert.False(t, tech.OnShift(at(28, 11)), "Monday 11-13: leaves the shift")
	assert.True(t, tech.OnShift(at(29, 14)), "Tuesday")
	assert.False(t, tech.OnShift(at(30, 8)), "Wednesday: no shift")

	assert.False(t, tech.Covers(domain.Place{}), "no place named: an area-only technician never matches")
	assert.False(t, tech.Covers(domain.Place{City: " ", Postcode: ""}), "blank is no place")
	assert.True(t, tech.Covers(domain.Place{City: "Utrecht"}))
	assert.True(t, tech.Covers(domain.Place{City: "Amsterdam", Postcode: "1011 AB"}), "either key matches")
	assert.False(t, tech.Covers(domain.Place{City: "Amsterdam", Postcode: "1012 CD"}))
	assert.False(t, tech.Covers(domain.Place{Postcode: "3511"}))
	assert.True(t, domain.Technician{Areas: []string{domain.AnyArea}}.Covers(domain.Place{City: "anywhere"}))
	assert.True(t, domain.Technician{Areas: []string{domain.AnyArea}}.Covers(domain.Place{}), "'*' covers a request with no place")
	assert.False(t, domain.Technician{Areas: []string{""}}.Covers(domain.Place{}), "an empty area is not a wildcard")
	assert.False(t, domain.Technician{}.Covers(domain.Place{City: "Utrecht"}), "no areas: covers no named place")

	assert.True(t, tech.CanTake(at(28, 8), domain.Place{City: "utrecht"}))
	assert.False(t, tech.CanTake(at(28, 8), domain.Place{City: "rotterdam"}))
	assert.False(t, tech.CanTake(at(28, 12), domain.Place{City: "utrecht"}))
	assert.Len(t, domain.WorkWeek(8, 16), 5)
}

func TestTechnicianValidated(t *testing.T) {
	ok, err := domain.Technician{ID: "TECH-9", Name: "  Ann ", Shifts: domain.WorkWeek(8, 16), Areas: []string{"Utrecht", "utrecht"}}.Validated()
	require.NoError(t, err)
	assert.Equal(t, "Ann", ok.Name)
	assert.Equal(t, []string{"utrecht"}, ok.Areas)

	for name, bad := range map[string]domain.Technician{
		"id":    {ID: "bad id", Name: "x"},
		"name":  {ID: "T", Name: " "},
		"long":  {ID: "T", Name: strings.Repeat("n", 101)},
		"shift": {ID: "T", Name: "x", Shifts: []domain.Shift{{Start: 5, End: 1}}},
		"area":  {ID: "T", Name: "x", Areas: []string{" "}},
	} {
		_, err := bad.Validated()
		assert.True(t, domain.IsValidation(err), name)
	}
	assert.True(t, domain.ValidTechnicianID("TECH-001"))
	assert.False(t, domain.ValidTechnicianID("-x"))
	assert.False(t, domain.ValidTechnicianID(strings.Repeat("a", 33)))
}
