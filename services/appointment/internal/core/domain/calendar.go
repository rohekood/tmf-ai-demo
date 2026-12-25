package domain

import "time"

// Slot is one bookable time window.
type Slot struct{ Start, End time.Time }

// Calendar is the rule that generates the bookable slots: every working day, SlotsPerDay windows
// of SlotHours from DayStartHour (UTC), for HorizonDays ahead. Slots are computed, never stored;
// only the booked ones are in the database.
type Calendar struct {
	DayStartHour int
	SlotHours    int
	SlotsPerDay  int
	HorizonDays  int
}

// DefaultCalendar is four two-hour slots a weekday from 08:00 UTC, for two weeks ahead.
func DefaultCalendar() Calendar {
	return Calendar{DayStartHour: 8, SlotHours: 2, SlotsPerDay: 4, HorizonDays: 14}
}

// Horizon is the last instant a slot may end at, counted from now.
func (c Calendar) Horizon(now time.Time) time.Time {
	return now.UTC().Add(time.Duration(c.HorizonDays) * 24 * time.Hour)
}

// Slots lists the slots that start at or after both from and now and end by to and by the
// horizon, in time order.
func (c Calendar) Slots(from, to, now time.Time) []Slot {
	if h := c.Horizon(now); to.After(h) {
		to = h
	}
	if from.Before(now) {
		from = now
	}
	var out []Slot
	day := time.Date(from.UTC().Year(), from.UTC().Month(), from.UTC().Day(), 0, 0, 0, 0, time.UTC)
	for ; day.Before(to); day = day.AddDate(0, 0, 1) {
		if wd := day.Weekday(); wd == time.Saturday || wd == time.Sunday {
			continue
		}
		for i := 0; i < c.SlotsPerDay; i++ {
			start := day.Add(time.Duration(c.DayStartHour+i*c.SlotHours) * time.Hour)
			end := start.Add(time.Duration(c.SlotHours) * time.Hour)
			if !start.Before(from) && !end.After(to) {
				out = append(out, Slot{Start: start, End: end})
			}
		}
	}
	return out
}

// Offers reports whether start and end are exactly one bookable slot at now.
func (c Calendar) Offers(start, end, now time.Time) bool {
	for _, s := range c.Slots(start, end, now) {
		if s.Start.Equal(start) && s.End.Equal(end) {
			return true
		}
	}
	return false
}
