package domain

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// AnyArea is the coverage area that matches every place: a technician covering it works anywhere.
const AnyArea = "*"

const (
	maxAreaLength = 64
	maxNameLength = 100
	minutesPerDay = 24 * 60
)

var clockPattern = regexp.MustCompile(`^[0-9]{2}:[0-9]{2}$`)

var technicianIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,31}$`)

// ValidTechnicianID reports whether id has the shape of a technician id (letters, digits, dot,
// underscore and hyphen, at most 32 characters, starting with a letter or digit).
func ValidTechnicianID(id string) bool { return technicianIDPattern.MatchString(id) }

// Shift is one weekly recurring working window of a technician: on Weekday (UTC) from Start to End,
// both in minutes since midnight UTC (End may be 1440, midnight at the end of the day).
type Shift struct {
	Weekday    time.Weekday
	Start, End int
}

// WorkWeek returns the same window on Monday to Friday, in whole hours (UTC).
func WorkWeek(startHour, endHour int) []Shift {
	var out []Shift
	for d := time.Monday; d <= time.Friday; d++ {
		out = append(out, Shift{Weekday: d, Start: startHour * 60, End: endHour * 60})
	}
	return out
}

// ParseClock reads "HH:MM" (00:00 to 24:00) as minutes since midnight.
func ParseClock(s string) (int, error) {
	if !clockPattern.MatchString(s) {
		return 0, Invalid("time %q must be HH:MM between 00:00 and 24:00", s)
	}
	h, _ := strconv.Atoi(s[:2])
	m, _ := strconv.Atoi(s[3:])
	if m > 59 || h*60+m > minutesPerDay {
		return 0, Invalid("time %q must be HH:MM between 00:00 and 24:00", s)
	}
	return h*60 + m, nil
}

// FormatClock is the HH:MM of minutes since midnight.
func FormatClock(minutes int) string { return fmt.Sprintf("%02d:%02d", minutes/60, minutes%60) }

// NormalizeShifts validates the windows and returns them in weekday and time order with the
// overlapping or touching ones of a day merged (so a slot spanning two adjacent windows fits).
func NormalizeShifts(in []Shift) ([]Shift, error) {
	for _, s := range in {
		if s.Weekday < time.Sunday || s.Weekday > time.Saturday {
			return nil, Invalid("dayOfWeek is not a day of the week")
		}
		if s.Start < 0 || s.End > minutesPerDay || s.End <= s.Start {
			return nil, Invalid("a shift must end after it starts, within one day")
		}
	}
	sorted := slices.Clone(in)
	slices.SortFunc(sorted, func(a, b Shift) int {
		if a.Weekday != b.Weekday {
			return int(a.Weekday) - int(b.Weekday)
		}
		return a.Start - b.Start
	})
	out := []Shift{}
	for _, s := range sorted {
		if n := len(out); n > 0 && out[n-1].Weekday == s.Weekday && s.Start <= out[n-1].End {
			out[n-1].End = max(out[n-1].End, s.End)
			continue
		}
		out = append(out, s)
	}
	return out, nil
}

// AreaKey is the form in which places and coverage areas are compared: lower case, no white space
// ("1011 AB" and "1011ab" are one postcode, "Den Haag" and "denhaag" one city).
func AreaKey(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), ""))
}

// NormalizeAreas validates the coverage areas and returns them as AreaKeys, sorted, without
// duplicates. An area is a city or a postcode as written in the request's place, or AnyArea.
func NormalizeAreas(in []string) ([]string, error) {
	out := []string{}
	for _, a := range in {
		k := AreaKey(a)
		if k == "" || utf8.RuneCountInString(k) > maxAreaLength {
			return nil, Invalid("a coverage area must be a city, a postcode or %q (at most %d characters)", AnyArea, maxAreaLength)
		}
		out = append(out, k)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// Place is where the work is: the coarse location a slot search or booking names, used only to
// pick technicians who cover it. The street address never enters the service; an address id is an
// opaque token (PlaceID) it neither decodes nor resolves.
type Place struct {
	City     string
	Postcode string
}

// IsZero reports whether no place was named: only technicians covering AnyArea can then take the work.
func (p Place) IsZero() bool { return AreaKey(p.City) == "" && AreaKey(p.Postcode) == "" }

// Validate refuses a city or postcode too long to be one.
func (p Place) Validate() error {
	if utf8.RuneCountInString(AreaKey(p.City)) > maxAreaLength || utf8.RuneCountInString(AreaKey(p.Postcode)) > maxAreaLength {
		return Invalid("a city or postcode of the place is at most %d characters", maxAreaLength)
	}
	return nil
}

// Technician is a field technician: who they are, when they work (weekly shifts, UTC) and where
// (coverage areas). A technician with no shifts is never offered; the slot calendar (Calendar) is
// still the outer limit of what can be booked.
type Technician struct {
	ID     string
	Name   string
	Shifts []Shift
	Areas  []string
}

// Validated returns the technician with normalized shifts and areas, or a ValidationError.
func (t Technician) Validated() (Technician, error) {
	if !ValidTechnicianID(t.ID) {
		return t, Invalid("technician id must be 1 to 32 letters, digits, '.', '_' or '-'")
	}
	t.Name = strings.TrimSpace(t.Name)
	if t.Name == "" || utf8.RuneCountInString(t.Name) > maxNameLength {
		return t, Invalid("technician name is required (at most %d characters)", maxNameLength)
	}
	var err error
	if t.Shifts, err = NormalizeShifts(t.Shifts); err != nil {
		return t, err
	}
	if t.Areas, err = NormalizeAreas(t.Areas); err != nil {
		return t, err
	}
	return t, nil
}

// OnShift reports whether the slot lies inside one shift window of its weekday (UTC).
func (t Technician) OnShift(s Slot) bool {
	start := s.Start.UTC()
	from := start.Hour()*60 + start.Minute()
	to := from + int(s.End.Sub(s.Start)/time.Minute)
	for _, sh := range t.Shifts {
		if sh.Weekday == start.Weekday() && sh.Start <= from && to <= sh.End {
			return true
		}
	}
	return false
}

// Covers reports whether the technician works at the place: always when they cover AnyArea, else
// when their areas include the place's city or postcode. A request that names no place is not a way
// around coverage: only a technician covering AnyArea matches it (an area-only technician never does).
func (t Technician) Covers(p Place) bool {
	city, post := AreaKey(p.City), AreaKey(p.Postcode)
	for _, a := range t.Areas {
		if a == AnyArea || (a != "" && (a == city || a == post)) {
			return true
		}
	}
	return false
}

// CanTake reports whether the technician has a shift covering the slot and covers the place.
func (t Technician) CanTake(s Slot, p Place) bool { return t.OnShift(s) && t.Covers(p) }
