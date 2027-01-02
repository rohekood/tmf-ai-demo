package domain

import (
	"fmt"
	"time"
)

// Bill cycle. TMF678 (Customer Bill Management) bills a billing account once per bill cycle: the
// CustomerBill carries the billingPeriod it covers (startDateTime, endDateTime) and the
// BillCycle says when that bill is made (the billing date of the cycle, TMF678 BillCycle). This
// service bills by calendar month, so the cycle is: the bill of the month that ended is made on
// the cycle day of the month after it, in UTC. The day is a business value (the owner has not
// decided it), so it is configuration with a default.
const (
	// DefaultCycleDay is the day of the month on which the bill of the month that ended is made,
	// unless BILL_CYCLE_DAY says otherwise: the first, as soon as the month is over.
	DefaultCycleDay = 1
	// MaxCycleDay is the last day a cycle day can be: every month has it, so the cycle is due in
	// every month, February included.
	MaxCycleDay = 28
)

// ValidateCycleDay refuses a cycle day outside 1 to MaxCycleDay.
func ValidateCycleDay(day int) error {
	if day < 1 || day > MaxCycleDay {
		return fmt.Errorf("the bill cycle day must be from 1 to %d, got %d", MaxCycleDay, day)
	}
	return nil
}

// CyclePeriod returns the billing period ("YYYY-MM") of the month that ended before now and whether
// its bill is due: from the cycle day of the current month (UTC) on. Every instant of a month has
// the same answer for the period (the previous month), so an account billed early in the window is
// never billed for it a second time by a later pass.
func CyclePeriod(now time.Time, day int) (period string, due bool) {
	u := now.UTC()
	first := time.Date(u.Year(), u.Month(), 1, 0, 0, 0, 0, time.UTC)
	return first.AddDate(0, -1, 0).Format("2006-01"), u.Day() >= day
}

// CycleResult is what one pass of the cycle did.
type CycleResult struct {
	// Period is the month the pass billed; Due is false, and nothing was done, before the cycle day.
	Period string
	Due    bool
	// Accounts is how many billing accounts the pass ran the bill run for, Failed how many of them
	// failed (they are tried again by the next pass) and Bills how many bills the runs made.
	Accounts, Failed, Bills int
	// Deferred is how many accounts the run left without a cycle run because a charge is held for a
	// reason that passes by itself (HeldTransient): the next pass runs them again.
	Deferred int
}

// HeldTransient tells whether a charge held for the reason will be billed by a later run without
// anyone doing anything (the order's completion event or the payment is still to arrive), unlike a
// charge held for good (an unknown tax rate, a malformed charge, a terminated product).
func HeldTransient(reason string) bool {
	return reason == HeldOrderNotRecorded || reason == HeldPaymentNotFound
}
