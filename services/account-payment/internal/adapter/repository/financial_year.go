package repository

import (
	"fmt"
	"time"
)

// FinancialYearEnd is the last day of the financial year, a month and a day (PERSONAL_DATA.md 4.7:
// payment records are kept 7 years from the end of the financial year of issue). It is a deployer
// setting, not a fact about the business: DefaultFinancialYearEnd (31 December) is only what a
// deployment gets until it says otherwise.
//
// 29 February is accepted and means "the last day of February": the year ends on 29 February in a
// leap year and on 28 February in the others. Rejected: refusing it (a business whose year ends on the
// last day of February is real), and reading it as 1 March in common years (the year would end a day
// late and the records would be deleted a day late, but the setting would say something else).
type FinancialYearEnd struct {
	Month, Day int
}

// DefaultFinancialYearEnd is the calendar year, the default of ACCOUNT_PAYMENT_FINANCIAL_YEAR_END.
var DefaultFinancialYearEnd = FinancialYearEnd{Month: 12, Day: 31}

// ParseFinancialYearEnd reads "MM-DD" (two digits each) and refuses a day the month does not have;
// 02-29 is allowed (see FinancialYearEnd). An empty string is the default.
func ParseFinancialYearEnd(s string) (FinancialYearEnd, error) {
	if s == "" {
		return DefaultFinancialYearEnd, nil
	}
	// 2000 is a leap year, so only 02-30 and later are refused for February.
	t, err := time.Parse("2006-01-02", "2000-"+s)
	if err != nil || len(s) != len("01-02") {
		return FinancialYearEnd{}, fmt.Errorf("%q is not a month and day: use MM-DD such as 12-31 or 03-31", s)
	}
	return FinancialYearEnd{Month: int(t.Month()), Day: t.Day()}, nil
}

// String is the setting's own form, MM-DD.
func (f FinancialYearEnd) String() string { return fmt.Sprintf("%02d-%02d", f.Month, f.Day) }

// purgeCutoffSQL is the SQL for the first day after the financial year that contains the payment's
// date, in UTC (payment_date is a timestamp without time zone, written in UTC): the payment's year,
// plus one when its month and day are after the year end, gives the year the financial year ends in;
// the day after the end is the end day plus one, but never past the first of the next month, which
// is what keeps 29 February meaning "the last day of February". The month and day are validated
// integers, so they are written into the statement.
func (f FinancialYearEnd) purgeCutoffSQL() string {
	year := fmt.Sprintf(`(extract(year FROM p.payment_date)::int + CASE WHEN (extract(month FROM p.payment_date)::int, extract(day FROM p.payment_date)::int) > (%d, %d) THEN 1 ELSE 0 END)`, f.Month, f.Day)
	first := fmt.Sprintf("make_date(%s, %d, 1)", year, f.Month)
	return fmt.Sprintf("LEAST(%s + interval '1 month', %s + %d * interval '1 day')", first, first, f.Day)
}
