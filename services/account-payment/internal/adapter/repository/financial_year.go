package repository

import (
	"database/sql"
	"fmt"
	"regexp"
	"time"
	_ "time/tzdata" // the zone names must resolve in a minimal image as well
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
//
// The year end is a local business date, so Zone (an IANA name, default DefaultFinancialYearZone) is the
// time zone in which a payment's date is read: a payment at 23:30 UTC on 31 December is already 1 January
// in Amsterdam and belongs to the next financial year. Rejected: reading payment_date in UTC (the payment
// would be deleted a year early, under-running the legal retention).
type FinancialYearEnd struct {
	Month, Day int
	Zone       string // IANA time zone name; empty means DefaultFinancialYearZone
}

// DefaultFinancialYearZone is the default of ACCOUNT_PAYMENT_FINANCIAL_YEAR_TIMEZONE.
const DefaultFinancialYearZone = "Europe/Amsterdam"

var zoneName = regexp.MustCompile(`^[A-Za-z0-9_+\-]+(/[A-Za-z0-9_+\-]+)*$`)

// ParseFinancialYearZone validates an IANA time zone name (it must be known to Go and written the way
// PostgreSQL reads it); an empty string is DefaultFinancialYearZone.
func ParseFinancialYearZone(s string) (string, error) {
	if s == "" {
		return DefaultFinancialYearZone, nil
	}
	if !zoneName.MatchString(s) || s == "Local" {
		return "", fmt.Errorf("%q is not an IANA time zone name such as Europe/Amsterdam", s)
	}
	if _, err := time.LoadLocation(s); err != nil {
		return "", fmt.Errorf("%q is not an IANA time zone name such as Europe/Amsterdam", s)
	}
	return s, nil
}

func (f FinancialYearEnd) zone() string {
	if f.Zone == "" {
		return DefaultFinancialYearZone
	}
	return f.Zone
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
// date, @months months later, as a LOCAL timestamp without time zone (local midnight in the business
// zone). The payment's date (UTC, without time zone) is read in the business zone: the local year, plus
// one when its month and day are after the year end, gives the year the financial year ends in; the day
// after the end is the end day plus one, but never past the first of the next month, which is what keeps
// 29 February meaning "the last day of February". The months are added to the first of the year end's
// month (never to the day after the end): a month addition clamps the day, so adding them to 29 February
// would land on 28 February and purge a day early. All of it stays local on purpose (see purgeAtSQL).
// The zone and months are the named parameters @zone and @months, so no name is written into the
// statement; the month and day are validated integers.
func (f FinancialYearEnd) purgeCutoffSQL() string {
	local := "((p.payment_date AT TIME ZONE 'UTC') AT TIME ZONE @zone)"
	year := fmt.Sprintf(`(extract(year FROM %[1]s)::int + CASE WHEN (extract(month FROM %[1]s)::int, extract(day FROM %[1]s)::int) > (%[2]d, %[3]d) THEN 1 ELSE 0 END)`, local, f.Month, f.Day)
	first := fmt.Sprintf("(make_date(%s, %d, 1) + make_interval(months => @months))", year, f.Month)
	return fmt.Sprintf("LEAST(%s + interval '1 month', %s + %d * interval '1 day')", first, first, f.Day)
}

// purgeAtSQL is the instant (timestamptz) from which a payment may be purged: the local cutoff read as
// local time in the business zone (timestamp AT TIME ZONE zone gives a timestamptz). Parameters: @zone
// and @months. Rejected: adding the months to the UTC instant of the cutoff (the retention would end an
// hour early across a DST change, a day early for 29 February).
func (f FinancialYearEnd) purgeAtSQL() string {
	return "(" + f.purgeCutoffSQL() + " AT TIME ZONE @zone)"
}

// purgeArgs are the named parameters purgeAtSQL needs.
func (f FinancialYearEnd) purgeArgs(months int) []any {
	return []any{sql.Named("zone", f.zone()), sql.Named("months", months)}
}
