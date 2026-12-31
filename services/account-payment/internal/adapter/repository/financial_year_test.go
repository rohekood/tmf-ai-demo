package repository_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
		"calendar year, last moment":       {repository.FinancialYearEnd{Month: 12, Day: 31}, "2025-12-31 23:59:59", "2026-01-01 00:00:00"},
		"calendar year, first moment":      {repository.FinancialYearEnd{Month: 12, Day: 31}, "2026-01-01 00:00:00", "2027-01-01 00:00:00"},
		"march, last moment":               {repository.FinancialYearEnd{Month: 3, Day: 31}, "2025-03-31 23:59:59", "2025-04-01 00:00:00"},
		"march, first moment":              {repository.FinancialYearEnd{Month: 3, Day: 31}, "2025-04-01 00:00:00", "2026-04-01 00:00:00"},
		"march, in the next calendar year": {repository.FinancialYearEnd{Month: 3, Day: 31}, "2025-11-15 10:00:00", "2026-04-01 00:00:00"},
		"june":                             {repository.FinancialYearEnd{Month: 6, Day: 30}, "2025-06-30 12:00:00", "2025-07-01 00:00:00"},
		"year ends on 1 january":           {repository.FinancialYearEnd{Month: 1, Day: 1}, "2025-01-01 08:00:00", "2025-01-02 00:00:00"},
		"year ends on 1 january, after it": {repository.FinancialYearEnd{Month: 1, Day: 1}, "2025-01-02 00:00:00", "2026-01-02 00:00:00"},
		"29 feb, leap year, the 29th":      {repository.FinancialYearEnd{Month: 2, Day: 29}, "2024-02-29 20:00:00", "2024-03-01 00:00:00"},
		"29 feb, leap year, 1 march":       {repository.FinancialYearEnd{Month: 2, Day: 29}, "2024-03-01 00:00:00", "2025-03-01 00:00:00"},
		"29 feb, common year, the 28th":    {repository.FinancialYearEnd{Month: 2, Day: 29}, "2025-02-28 23:59:59", "2025-03-01 00:00:00"},
		"29 feb, common year, 1 march":     {repository.FinancialYearEnd{Month: 2, Day: 29}, "2025-03-01 00:00:00", "2026-03-01 00:00:00"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := repository.PurgeCutoff(db, tc.end, d(tc.paid))
			require.NoError(t, err)
			assert.True(t, d(tc.want).Equal(got.UTC()), "want %s, got %s", tc.want, got)
		})
	}
}

// With a financial year that ends on 31 March the job keeps a payment until 84 months after that day:
// the calendar year would delete the payments of the year's first months up to 11 months early.
func TestPurgeErasedUsesTheFinancialYearEnd(t *testing.T) {
	db := setupDB(t)
	eraser := repository.NewEraser(db, testKeys(t), outboxKeep, repository.FinancialYearEnd{Month: 3, Day: 31})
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
