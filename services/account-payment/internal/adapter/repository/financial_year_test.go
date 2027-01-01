package repository_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/account-payment/internal/adapter/repository"
)

func TestParseFinancialYearEnd(t *testing.T) {
	for in, want := range map[string]repository.FinancialYearEnd{
		"":      {Month: 12, Day: 31},
		"12-31": {Month: 12, Day: 31},
		"03-31": {Month: 3, Day: 31},
		"06-30": {Month: 6, Day: 30},
		"02-29": {Month: 2, Day: 29},
		"01-01": {Month: 1, Day: 1},
	} {
		got, err := repository.ParseFinancialYearEnd(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	got, _ := repository.ParseFinancialYearEnd("03-31")
	assert.Equal(t, "03-31", got.String())

	for _, in := range []string{"02-30", "04-31", "13-01", "00-10", "12-00", "3-31", "03-1", "2026-03-31", "march", " 03-31", "03/31"} {
		_, err := repository.ParseFinancialYearEnd(in)
		assert.Error(t, err, in)
	}
}

// The cutoff is the first day after the financial year of the payment date: the last moment of a
// year is in it, the first moment of the next is not; 02-29 is the last day of February.
func TestPurgeCutoffIsTheDayAfterTheFinancialYear(t *testing.T) {
	db := setupDB(t)
	d := func(s string) time.Time {
		v, err := time.Parse("2006-01-02 15:04:05", s)
		require.NoError(t, err)
		return v
	}
	for name, tc := range map[string]struct {
		end  repository.FinancialYearEnd
		paid string
		want string
	}{
		"calendar year, last moment":       {repository.FinancialYearEnd{Month: 12, Day: 31, Zone: "UTC"}, "2025-12-31 23:59:59", "2026-01-01 00:00:00"},
		"calendar year, first moment":      {repository.FinancialYearEnd{Month: 12, Day: 31, Zone: "UTC"}, "2026-01-01 00:00:00", "2027-01-01 00:00:00"},
		"march, last moment":               {repository.FinancialYearEnd{Month: 3, Day: 31, Zone: "UTC"}, "2025-03-31 23:59:59", "2025-04-01 00:00:00"},
		"march, first moment":              {repository.FinancialYearEnd{Month: 3, Day: 31, Zone: "UTC"}, "2025-04-01 00:00:00", "2026-04-01 00:00:00"},
		"march, in the next calendar year": {repository.FinancialYearEnd{Month: 3, Day: 31, Zone: "UTC"}, "2025-11-15 10:00:00", "2026-04-01 00:00:00"},
		"june":                             {repository.FinancialYearEnd{Month: 6, Day: 30, Zone: "UTC"}, "2025-06-30 12:00:00", "2025-07-01 00:00:00"},
		"year ends on 1 january":           {repository.FinancialYearEnd{Month: 1, Day: 1, Zone: "UTC"}, "2025-01-01 08:00:00", "2025-01-02 00:00:00"},
		"year ends on 1 january, after it": {repository.FinancialYearEnd{Month: 1, Day: 1, Zone: "UTC"}, "2025-01-02 00:00:00", "2026-01-02 00:00:00"},
		"29 feb, leap year, the 29th":      {repository.FinancialYearEnd{Month: 2, Day: 29, Zone: "UTC"}, "2024-02-29 20:00:00", "2024-03-01 00:00:00"},
		"29 feb, leap year, 1 march":       {repository.FinancialYearEnd{Month: 2, Day: 29, Zone: "UTC"}, "2024-03-01 00:00:00", "2025-03-01 00:00:00"},
		"29 feb, common year, the 28th":    {repository.FinancialYearEnd{Month: 2, Day: 29, Zone: "UTC"}, "2025-02-28 23:59:59", "2025-03-01 00:00:00"},
		"29 feb, common year, 1 march":     {repository.FinancialYearEnd{Month: 2, Day: 29, Zone: "UTC"}, "2025-03-01 00:00:00", "2026-03-01 00:00:00"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := repository.PurgeCutoff(db, tc.end, d(tc.paid))
			require.NoError(t, err)
			assert.True(t, d(tc.want).Equal(got.UTC()), "want %s, got %s", tc.want, got)
		})
	}
}

// The payment's date is read in the business zone and the cutoff is converted back to UTC: the year
// end is a local date. A payment at 23:30 UTC on 31 December is 1 January in Amsterdam, so it belongs
// to the next year; in summer time (UTC+2) 22:30 UTC on 31 March is already 1 April.
func TestPurgeCutoffIsEvaluatedInTheBusinessZone(t *testing.T) {
	db := setupDB(t)
	d := func(s string) time.Time {
		v, err := time.Parse("2006-01-02 15:04:05", s)
		require.NoError(t, err)
		return v
	}
	cal := repository.FinancialYearEnd{Month: 12, Day: 31, Zone: "Europe/Amsterdam"}
	mar := repository.FinancialYearEnd{Month: 3, Day: 31, Zone: "Europe/Amsterdam"}
	for name, tc := range map[string]struct {
		end  repository.FinancialYearEnd
		paid string
		want string
	}{
		// Winter (UTC+1): local midnight 1 Jan is 23:00 UTC on 31 Dec.
		"winter, 23:30 UTC on the year end is next year": {cal, "2025-12-31 23:30:00", "2026-12-31 23:00:00"},
		"winter, 22:59 UTC on the year end is this year": {cal, "2025-12-31 22:59:59", "2025-12-31 23:00:00"},
		// Summer (UTC+2): local midnight 1 Apr is 22:00 UTC on 31 Mar.
		"summer, 22:30 UTC on the year end is next year": {mar, "2025-03-31 22:30:00", "2026-03-31 22:00:00"},
		"summer, 21:59 UTC on the year end is this year": {mar, "2025-03-31 21:59:59", "2025-03-31 22:00:00"},
		"default zone is Amsterdam":                      {repository.FinancialYearEnd{Month: 12, Day: 31}, "2025-12-31 23:30:00", "2026-12-31 23:00:00"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := repository.PurgeCutoff(db, tc.end, d(tc.paid))
			require.NoError(t, err)
			assert.True(t, d(tc.want).Equal(got.UTC()), "want %s, got %s", tc.want, got)
		})
	}
}

func TestParseFinancialYearZone(t *testing.T) {
	got, err := repository.ParseFinancialYearZone("")
	require.NoError(t, err)
	assert.Equal(t, "Europe/Amsterdam", got)
	got, err = repository.ParseFinancialYearZone("America/Argentina/Buenos_Aires")
	require.NoError(t, err)
	assert.Equal(t, "America/Argentina/Buenos_Aires", got)
	for _, in := range []string{"Mars/Olympus", "Local", "UTC'; DROP", "Europe//Amsterdam", "../etc"} {
		_, err := repository.ParseFinancialYearZone(in)
		assert.Error(t, err, in)
	}
}

// The retention job keeps a payment made in the last hour (UTC) of a financial year, which is the next
// year's in the business zone, until the correct cutoff, and deletes it right after.
func TestPurgeErasedKeepsAPaymentOfTheNextLocalYear(t *testing.T) {
	db := setupDB(t)
	for name, tc := range map[string]struct {
		end        repository.FinancialYearEnd
		paid       time.Time // in the last hour (UTC) of the year end, the next local year
		cutoff     time.Time // the cutoff in UTC: local midnight after the next year's end, 84 months later
		wantKept   time.Time
		wantPurged time.Time
	}{
		"winter": {
			repository.FinancialYearEnd{Month: 12, Day: 31, Zone: "Europe/Amsterdam"}, time.Date(2018, 12, 31, 23, 30, 0, 0, time.UTC),
			time.Date(2026, 12, 31, 23, 0, 0, 0, time.UTC), time.Date(2026, 12, 31, 22, 59, 0, 0, time.UTC), time.Date(2026, 12, 31, 23, 0, 0, 0, time.UTC),
		},
		"summer": {
			repository.FinancialYearEnd{Month: 3, Day: 31, Zone: "Europe/Amsterdam"}, time.Date(2019, 3, 31, 22, 30, 0, 0, time.UTC),
			time.Date(2027, 3, 31, 22, 0, 0, 0, time.UTC), time.Date(2027, 3, 31, 21, 59, 0, 0, time.UTC), time.Date(2027, 3, 31, 22, 0, 0, 0, time.UTC),
		},
	} {
		t.Run(name, func(t *testing.T) {
			eraser := repository.NewEraser(db, testKeys(t), outboxKeep, tc.end)
			s := seed(t, db, "cust-"+uuid.NewString())
			require.NoError(t, eraser.EraseCustomer(context.Background(), s.customer))
			ageAccount(t, db, s, tc.paid.AddDate(-9, 0, 0), tc.paid, tc.paid)
			// A UTC reading would have deleted it a year earlier than tc.cutoff.
			eraser.SetNow(func() time.Time { return tc.wantKept })
			_, err := eraser.PurgeErased(context.Background(), legalMonths)
			require.NoError(t, err)
			assert.True(t, exists(t, db, "payments", s.payments[0].ID), "kept until the local cutoff")
			eraser.SetNow(func() time.Time { return tc.wantPurged })
			_, err = eraser.PurgeErased(context.Background(), legalMonths)
			require.NoError(t, err)
			assert.False(t, exists(t, db, "payments", s.payments[0].ID), "deleted at the local cutoff")
		})
	}
}

// With a financial year that ends on 31 March the job keeps a payment until 84 months after that day:
// the calendar year would delete the payments of the year's first months up to 11 months early.
func TestPurgeErasedUsesTheFinancialYearEnd(t *testing.T) {
	db := setupDB(t)
	eraser := repository.NewEraser(db, testKeys(t), outboxKeep, repository.FinancialYearEnd{Month: 3, Day: 31, Zone: "UTC"})
	now := time.Now().UTC()
	// y: the latest year whose financial year (ending 31 March y) ended 84 months ago or more.
	y := now.Year() - 7
	if time.Date(y+7, 4, 1, 0, 0, 0, 0, time.UTC).After(now) {
		y--
	}
	at := func(year int, month time.Month, day, hour int) time.Time {
		return time.Date(year, month, day, hour, 0, 0, 0, time.UTC)
	}

	s := seed(t, db, "cust-"+uuid.NewString())
	require.NoError(t, eraser.EraseCustomer(context.Background(), s.customer))
	ageAccount(t, db, s, at(y-9, 1, 1, 0), at(y, 3, 31, 23), at(y, 4, 1, 0))
	// payments[0]: the last hour of the financial year that ended 84 months ago: goes.
	// payments[1]: the first hour of the next one, which ends a year later: stays.

	res, err := eraser.PurgeErased(context.Background(), legalMonths)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, res.Payments, int64(1))
	assert.False(t, exists(t, db, "payments", s.payments[0].ID), "the year ended 84 months ago")
	assert.True(t, exists(t, db, "payments", s.payments[1].ID), "its financial year ends a year later: the calendar year would have deleted it")
	assert.True(t, exists(t, db, "billing_accounts", s.account.ID), "a payment is left")

	// A payment of the financial year that ends the year after is kept as well, in its last hour.
	s2 := seed(t, db, "cust-"+uuid.NewString())
	require.NoError(t, eraser.EraseCustomer(context.Background(), s2.customer))
	ageAccount(t, db, s2, at(y-9, 1, 1, 0), at(y+1, 3, 31, 23), at(y+1, 3, 31, 23))
	_, err = eraser.PurgeErased(context.Background(), legalMonths)
	require.NoError(t, err)
	assert.True(t, exists(t, db, "payments", s2.payments[0].ID), "its financial year ends less than 84 months ago")
}

// The retention months are added in local time and the result is then read in the business zone: adding
// them to the UTC instant of the cutoff purged an hour early across a DST change (year end 26 October:
// 22:00 UTC instead of 23:00 UTC) and a whole day early for 29 February.
func TestPurgeAtAddsTheRetentionInLocalTime(t *testing.T) {
	db := setupDB(t)
	ams := func(s string) repository.FinancialYearEnd {
		f, err := repository.ParseFinancialYearEnd(s)
		require.NoError(t, err)
		f.Zone = "Europe/Amsterdam"
		return f
	}
	for name, tc := range map[string]struct {
		end  repository.FinancialYearEnd
		paid time.Time
		want time.Time // the purge instant, in UTC
	}{
		// Local midnight 27 Oct 2031 is CET (UTC+1): summer time ended on 26 Oct 2031.
		"10-26, payment in summer time, purge in winter time": {ams("10-26"), time.Date(2024, 6, 1, 10, 0, 0, 0, time.UTC), time.Date(2031, 10, 26, 23, 0, 0, 0, time.UTC)},
		// Year end 28 Feb 2001 (common): the day after is 1 Mar; 7 years later is 1 Mar 2008, local midnight is 23:00 UTC on 29 Feb.
		"02-29, common-year payment, leap-year purge": {ams("02-29"), time.Date(2000, 6, 1, 10, 0, 0, 0, time.UTC), time.Date(2008, 2, 29, 23, 0, 0, 0, time.UTC)},
		"02-29, leap-year payment, common-year purge": {ams("02-29"), time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC), time.Date(2031, 2, 28, 23, 0, 0, 0, time.UTC)},
		"02-28, leap-year payment, leap-year purge":   {ams("02-28"), time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC), time.Date(2031, 2, 28, 23, 0, 0, 0, time.UTC)},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := repository.PurgeAt(db, tc.end, tc.paid, legalMonths)
			require.NoError(t, err)
			assert.True(t, tc.want.Equal(got.UTC()), "want %s, got %s", tc.want, got.UTC())
		})
	}
}

// The retention job itself keeps the payment until local midnight after the year end, 84 months on.
func TestPurgeErasedAcrossADSTChangeWaitsForLocalMidnight(t *testing.T) {
	db := setupDB(t)
	end := repository.FinancialYearEnd{Month: 10, Day: 26, Zone: "Europe/Amsterdam"}
	paid := time.Date(2024, 6, 1, 10, 0, 0, 0, time.UTC)
	eraser := repository.NewEraser(db, testKeys(t), outboxKeep, end)
	s := seed(t, db, "cust-"+uuid.NewString())
	require.NoError(t, eraser.EraseCustomer(context.Background(), s.customer))
	ageAccount(t, db, s, paid.AddDate(-9, 0, 0), paid, paid)
	at := time.Date(2031, 10, 26, 23, 0, 0, 0, time.UTC)
	for _, now := range []time.Time{at.Add(-time.Hour), at.Add(-time.Second)} {
		eraser.SetNow(func() time.Time { return now })
		_, err := eraser.PurgeErased(context.Background(), legalMonths)
		require.NoError(t, err)
		assert.True(t, exists(t, db, "payments", s.payments[0].ID), "kept before local midnight, at %s", now)
	}
	eraser.SetNow(func() time.Time { return at })
	_, err := eraser.PurgeErased(context.Background(), legalMonths)
	require.NoError(t, err)
	assert.False(t, exists(t, db, "payments", s.payments[0].ID), "deleted at local midnight")
}

func lastDayOf(year int, month time.Month) int {
	return time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

// wantPurge computes the purge instant without SQL: the financial year that holds the payment ends on
// the year end day in the year it ends in; the months are added to the month of that year end (the
// retention need not be a whole number of years), and the purge is local midnight starting the day
// after the last day of that month's end day (29 February meaning the last of February).
func wantPurge(f repository.FinancialYearEnd, paid time.Time, loc *time.Location, months int) time.Time {
	local := paid.In(loc)
	year := local.Year()
	if int(local.Month())*100+local.Day() > f.Month*100+f.Day {
		year++
	}
	target := time.Date(year, time.Month(f.Month)+time.Month(months), 1, 0, 0, 0, 0, time.UTC)
	endDay := min(f.Day, lastDayOf(target.Year(), target.Month()))
	return time.Date(target.Year(), target.Month(), endDay+1, 0, 0, 0, 0, loc)
}

// For every year end, several payment years (DST in both directions, leap and common years) and three
// zones the purge instant is exactly local midnight starting the day after the end of the financial
// year, the retention later (84 months, and longer ones that are and are not whole years): never an
// hour or a day early.
func TestPurgeAtSweepNeverPurgesEarly(t *testing.T) {
	db := setupDB(t)
	for _, months := range []int{legalMonths, 90, 96, 143} {
		sweepPurgeAt(t, db, months)
	}
}

func sweepPurgeAt(t *testing.T, db *gorm.DB, months int) {
	t.Helper()
	for _, zone := range []string{"Europe/Amsterdam", "America/New_York", "Australia/Sydney"} {
		loc, err := time.LoadLocation(zone)
		require.NoError(t, err)
		checked := 0
		for day := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC); day.Year() == 2000; day = day.AddDate(0, 0, 1) {
			end := repository.FinancialYearEnd{Month: int(day.Month()), Day: day.Day(), Zone: zone}
			for _, year := range []int{2000, 2001, 2023, 2024, 2025, 2027} {
				// The year end day itself and the day after, at noon local time, plus a mid-year date.
				for _, paid := range []time.Time{
					time.Date(year, day.Month(), min(day.Day(), lastDayOf(year, day.Month())), 12, 0, 0, 0, loc),
					time.Date(year, day.Month(), min(day.Day(), lastDayOf(year, day.Month()))+1, 12, 0, 0, 0, loc),
					time.Date(year, 6, 1, 12, 0, 0, 0, loc),
				} {
					got, err := repository.PurgeAt(db, end, paid.UTC(), months)
					require.NoError(t, err)
					want := wantPurge(end, paid.UTC(), loc, months)
					require.True(t, want.Equal(got), "%d months, %s year end %s paid %s: want %s, got %s", months, zone, end, paid.UTC(), want.UTC(), got.UTC())
					checked++
				}
			}
		}
		assert.Equal(t, 366*6*3, checked, "%d months, %s", months, zone)
	}
}
