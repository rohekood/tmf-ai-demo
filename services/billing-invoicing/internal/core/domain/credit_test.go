package domain_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/billing-invoicing/internal/core/domain"
)

func utc(y int, m time.Month, d, h, min int) time.Time {
	return time.Date(y, m, d, h, min, 0, 0, time.UTC)
}

func TestChargePeriod_IsOneCalendarMonthFromTheUTCDateOfTheCharge(t *testing.T) {
	plus2 := time.FixedZone("plus2", 2*3600)
	for _, c := range []struct {
		name       string
		ratedAt    time.Time
		start, end time.Time
	}{
		{"an ordinary day", utc(2026, 12, 10, 8, 0), utc(2026, 12, 10, 0, 0), utc(2027, 1, 10, 0, 0)},
		{"31 January ends on the last day of a short February", utc(2027, 1, 31, 23, 59), utc(2027, 1, 31, 0, 0), utc(2027, 2, 28, 0, 0)},
		{"31 January of a leap year", utc(2028, 1, 31, 1, 0), utc(2028, 1, 31, 0, 0), utc(2028, 2, 29, 0, 0)},
		{"30 January", utc(2027, 1, 30, 0, 0), utc(2027, 1, 30, 0, 0), utc(2027, 2, 28, 0, 0)},
		{"31 December crosses the year", utc(2026, 12, 31, 12, 0), utc(2026, 12, 31, 0, 0), utc(2027, 1, 31, 0, 0)},
		{"31 March into 30-day April", utc(2026, 3, 31, 0, 0), utc(2026, 3, 31, 0, 0), utc(2026, 4, 30, 0, 0)},
		{"the date is the UTC one, not the zone of the instant", time.Date(2026, 12, 10, 1, 0, 0, 0, plus2), utc(2026, 12, 9, 0, 0), utc(2027, 1, 9, 0, 0)},
	} {
		start, end := domain.ChargePeriod(c.ratedAt)
		assert.Equal(t, c.start, start, c.name)
		assert.Equal(t, c.end, end, c.name)
	}
}

func TestUnusedDays_CountsWholeUTCDaysAndTheDayOfTheTerminationIsUsed(t *testing.T) {
	start, end := utc(2026, 12, 10, 0, 0), utc(2027, 1, 10, 0, 0) // 31 days
	plus2 := time.FixedZone("plus2", 2*3600)
	for _, c := range []struct {
		name       string
		at         time.Time
		wantUnused int
	}{
		{"ended on the first day: that day is used", utc(2026, 12, 10, 0, 0), 30},
		{"ended an instant before midnight of the first day", utc(2026, 12, 10, 23, 59), 30},
		{"ended in the second day", utc(2026, 12, 11, 0, 0), 29},
		{"ended mid-period", utc(2026, 12, 20, 15, 0), 20},
		{"ended on the last day: nothing is unused", utc(2027, 1, 9, 12, 0), 0},
		{"ended at the end of the period", utc(2027, 1, 10, 0, 0), 0},
		{"ended after the period", utc(2027, 3, 1, 0, 0), 0},
		{"ended before the period began: all of it is unused", utc(2026, 12, 1, 0, 0), 31},
		{"ended the day before the period began: all of it is unused", utc(2026, 12, 9, 12, 0), 31},
		{"ended two days before the period began: still no more than the period", utc(2026, 12, 8, 12, 0), 31},
		{"the date is the UTC one", time.Date(2026, 12, 20, 1, 0, 0, 0, plus2), 21},
	} {
		days, unused := domain.UnusedDays(start, end, c.at)
		assert.Equal(t, 31, days, c.name)
		assert.Equal(t, c.wantUnused, unused, c.name)
	}
	days, _ := domain.UnusedDays(utc(2027, 2, 1, 0, 0), utc(2027, 3, 1, 0, 0), start)
	assert.Equal(t, 28, days, "the days are those of the period, February has 28")
}

func TestProRata_RoundsHalfUpToTheMinorUnitInExactIntegerMath(t *testing.T) {
	for _, c := range []struct {
		amount       int64
		unused, days int
		want         int64
	}{
		{1000, 10, 30, 333},  // 333.33 down
		{1000, 20, 30, 667},  // 666.67 up
		{5, 1, 2, 3},         // exactly 2.5 goes up
		{1, 1, 2, 1},         // exactly 0.5 goes up
		{1, 1, 3, 0},         // 0.33 down
		{9999, 31, 31, 9999}, // all of it is exactly the amount
		{9999, 0, 31, 0},
		{9_000_000_000_000_000, 30, 31, 8_709_677_419_354_839}, // no overflow where int64 math would
	} {
		assert.Equal(t, c.want, domain.ProRata(c.amount, c.unused, c.days), fmt.Sprintf("%d x %d/%d", c.amount, c.unused, c.days))
	}
}

// ended is the termination of rated(n)'s item at the time.
func ended(at time.Time) domain.Termination {
	return domain.Termination{OrderID: "o1", ItemKey: "i1", At: at, TerminationOrderID: "t1"}
}

func newID() func() string {
	n := 0
	return func() string { n++; return fmt.Sprintf("credit-%d", n) }
}

func TestSettleCredits_CreditsTheUnusedDaysAtTheRateOfTheCharge(t *testing.T) {
	// rated(1): net 99.98, tax 20.00, gross 119.98, period 2026-12-10 to 2027-01-10 (31 days).
	// Ended on 2026-12-20: days 10..20 used (11), 20 unused.
	charges := []domain.RatedCharge{rated(1)}

	notes, settled := domain.SettleCredits("c1", charges, []domain.Termination{ended(utc(2026, 12, 20, 15, 0))}, now, newID())

	require.Len(t, notes, 1)
	require.Len(t, settled, 1)
	n := notes[0]
	assert.Equal(t, "credit-1", n.ID)
	assert.Equal(t, "c1", n.BillingAccountID)
	assert.Equal(t, chargeID(1), n.ChargeID)
	assert.Equal(t, "t1", n.TerminationOrderID)
	assert.Equal(t, "EUR", n.Currency)
	assert.Equal(t, utc(2026, 12, 10, 0, 0), n.PeriodStart)
	assert.Equal(t, utc(2027, 1, 10, 0, 0), n.PeriodEnd)
	assert.Equal(t, 31, n.DaysInPeriod)
	assert.Equal(t, 20, n.UnusedDays)
	assert.Equal(t, "0.2000", n.TaxRate, "the rate of the charge")
	assert.Equal(t, int64(6450), n.Net, "9998 x 20/31 = 6450.32 rounds down")
	assert.Equal(t, int64(1290), n.Tax, "6450 x 0.2 = 1290")
	assert.Equal(t, n.Net+n.Tax, n.Gross)
	assert.Equal(t, int64(11998), n.ChargeGross)
	assert.Equal(t, domain.CreditIssued, n.State)
	assert.Equal(t, now, n.IssuedAt)
	assert.Equal(t, utc(2026, 12, 20, 15, 0), n.TerminatedAt)
	assert.Contains(t, n.Description, "Credit for 20 of 31 unused days of order o1 item i1 (2026-12-10 to 2027-01-09)")
	assert.Equal(t, "o1", n.OrderID)
	assert.Equal(t, "i1", n.ItemID)
	assert.Equal(t, "off-1", n.OfferingID)
}

func TestSettleCredits_TheVATIsReversedAtTheRateOfTheChargeNotTodays(t *testing.T) {
	c := rated(1)
	c.Net, c.Tax, c.Gross, c.TaxRate = "100.00", "10.00", "110.00", "0.10" // sold at 10%, whatever the catalog says now
	notes, _ := domain.SettleCredits("c1", []domain.RatedCharge{c}, []domain.Termination{ended(utc(2026, 12, 19, 0, 0))}, now, newID())

	require.Len(t, notes, 1)
	assert.Equal(t, "0.1000", notes[0].TaxRate)
	assert.Equal(t, 21, notes[0].UnusedDays)
	assert.Equal(t, int64(6774), notes[0].Net, "10000 x 21/31 = 6774.19")
	assert.Equal(t, int64(677), notes[0].Tax, "6774 x 0.10 = 677.4: the rate of the charge, not 20%")
}

func TestSettleCredits_EndedOnTheDayOfTheChargeCreditsAllButThatDayAndATaxFreeChargeCreditsNoTax(t *testing.T) {
	// rated 2026-12-10T08:00; ended 2026-12-10T23:00: that day is used, the other 30 of 31 are not.
	notes, _ := domain.SettleCredits("c1", []domain.RatedCharge{rated(1)}, []domain.Termination{ended(utc(2026, 12, 10, 23, 0))}, now, newID())
	require.Len(t, notes, 1)
	assert.Equal(t, 30, notes[0].UnusedDays)
	assert.Equal(t, int64(9675), notes[0].Net, "9998 x 30/31 = 9675.48")
	assert.Equal(t, int64(1935), notes[0].Tax, "9675 x 0.2")
	assert.Equal(t, int64(11610), notes[0].Gross)

	zero := rated(2)
	zero.Tax, zero.Gross, zero.TaxRate = "0.00", "99.98", "0"
	notes, _ = domain.SettleCredits("c1", []domain.RatedCharge{zero}, []domain.Termination{ended(utc(2026, 12, 20, 0, 0))}, now, newID())
	require.Len(t, notes, 1)
	assert.Equal(t, int64(0), notes[0].Tax, "a real 0% rate credits no VAT")
	assert.Equal(t, notes[0].Net, notes[0].Gross)
}

// The VAT is rounded half a cent up: a fraction in [0.5, 1) goes up, so 0.6 of a cent is a cent
// and 0.4 is none (a rounding constant of a third would credit 0.6 as nothing).
func TestSettleCredits_TheCreditedVATIsRoundedHalfACentUp(t *testing.T) {
	for _, c := range []struct {
		net, gross string
		wantNet    int64
		wantTax    int64
	}{
		{"0.03", "0.13", 3, 1},  // 3 x 0.2 = 0.6 cents
		{"0.05", "0.15", 5, 1},  // exactly 1.0
		{"0.08", "0.18", 8, 2},  // 1.6
		{"0.12", "0.22", 12, 2}, // 2.4 rounds down
		{"0.02", "0.12", 2, 0},  // 0.4 rounds down
	} {
		ch := rated(1)
		ch.Net, ch.Tax, ch.Gross, ch.TaxRate = c.net, "0.10", c.gross, "0.2"
		notes, _ := domain.SettleCredits("c1", []domain.RatedCharge{ch}, []domain.Termination{ended(utc(2026, 12, 10, 23, 0))}, now, newID())
		require.Len(t, notes, 1, c.net)
		// 30 of 31 days are unused: the net is the pro-rata, rounded half up.
		assert.Equal(t, c.wantNet, notes[0].Net, c.net)
		assert.Equal(t, c.wantTax, notes[0].Tax, "VAT of net %d at 20%%", notes[0].Net)
	}
}

func TestSettleCredits_TheCreditedVATNeverExceedsTheChargesVAT(t *testing.T) {
	c := rated(1)
	c.Net, c.Tax, c.Gross, c.TaxRate = "1.00", "0.00", "1.00", "0.2" // a tax Rating rounded down to nothing
	notes, _ := domain.SettleCredits("c1", []domain.RatedCharge{c}, []domain.Termination{ended(utc(2026, 12, 10, 23, 0))}, now, newID())
	require.Len(t, notes, 1)
	assert.Equal(t, int64(0), notes[0].Tax)
	assert.Equal(t, int64(97), notes[0].Gross)
}

func TestSettleCredits_NothingToCreditStillSettlesTheTermination(t *testing.T) {
	// ended on the last day of the period: no unused day.
	notes, settled := domain.SettleCredits("c1", []domain.RatedCharge{rated(1)}, []domain.Termination{ended(utc(2027, 1, 9, 23, 0))}, now, newID())
	assert.Empty(t, notes)
	assert.Len(t, settled, 1, "decided: there is nothing to credit, so it is not looked at again")

	// the unused days are worth less than a cent.
	tiny := rated(2)
	tiny.Net, tiny.Tax, tiny.Gross = "0.01", "0.00", "0.01"
	notes, settled = domain.SettleCredits("c1", []domain.RatedCharge{tiny}, []domain.Termination{ended(utc(2027, 1, 8, 0, 0))}, now, newID())
	assert.Empty(t, notes)
	assert.Len(t, settled, 1)
}

func TestSettleCredits_LeavesUnsettledWhatItCannotCreditYet(t *testing.T) {
	end := utc(2026, 12, 20, 0, 0)
	late := rated(1)
	late.Date = "2026-12-21T00:00:00Z" // rated at or after the end: held, never invoiced
	atEnd := rated(2)
	atEnd.Date = "2026-12-20T00:00:00Z"
	oneTime := fee(3)
	otherItem := rated(4)
	otherItem.ItemID = "i2"
	noRate := rated(5)
	noRate.TaxRate = ""
	malformed := rated(6)
	malformed.Gross = "nonsense"
	mixed := []domain.RatedCharge{late, atEnd, oneTime, otherItem, noRate, malformed}

	notes, settled := domain.SettleCredits("c1", mixed, []domain.Termination{ended(end)}, now, newID())

	assert.Empty(t, notes)
	assert.Empty(t, settled, "no recurring charge of the item before the end that can be read: wait for the next run")

	notes, settled = domain.SettleCredits("c1", nil, []domain.Termination{ended(end)}, now, newID())
	assert.Empty(t, notes)
	assert.Empty(t, settled, "Rating has no charge yet")
}

func TestSettleCredits_SkipsSettledTerminationsAndPicksTheRightItem(t *testing.T) {
	done := ended(utc(2026, 12, 20, 0, 0))
	done.CreditSettled = true
	other := rated(2)
	other.ItemID = "i2"
	byPosition := rated(3)
	byPosition.ItemID = "#2"
	byPosition.OrderID = "o2"
	second := domain.Termination{OrderID: "o2", ItemKey: "2", At: utc(2026, 12, 20, 0, 0), TerminationOrderID: "t1"}

	notes, settled := domain.SettleCredits("c1", []domain.RatedCharge{rated(1), other, byPosition}, []domain.Termination{done, second}, now, newID())

	require.Len(t, notes, 1)
	assert.Equal(t, chargeID(3), notes[0].ChargeID, "the item without an id is found by its position")
	assert.Equal(t, []domain.Termination{second}, settled)
}

func TestApplyCredits_PutsTheCreditOnTheBillOfItsCurrencyAsANegativeLine(t *testing.T) {
	p := december(t)
	bills, _ := domain.Select("c1", p, []domain.RatedCharge{rated(1)}, nil, nil, fullyPaid(), now, ids())
	notes, _ := domain.SettleCredits("c1", []domain.RatedCharge{rated(9)}, []domain.Termination{ended(utc(2026, 12, 20, 15, 0))}, now, newID())

	out := domain.ApplyCredits(bills, notes, "c1", p, now, ids())

	require.Len(t, out, 1)
	b := out[0]
	require.Len(t, b.Lines, 2)
	l := b.Lines[1]
	assert.Equal(t, domain.TypeCredit, l.Type)
	assert.Equal(t, notes[0].ID, l.CreditNoteID)
	assert.Empty(t, l.ChargeID)
	assert.Equal(t, -notes[0].Net, l.Net)
	assert.Equal(t, -notes[0].Tax, l.Tax)
	assert.Equal(t, -notes[0].Gross, l.Gross)
	assert.Equal(t, "0.2000", l.TaxRate)
	assert.Equal(t, int64(0), l.Prepaid)
	assert.Equal(t, int64(11998-7740), b.Gross, "the charge less the credit (7740 = 6450 + 1290)")
	assert.Equal(t, int64(11998), b.Prepaid, "checkout paid the whole charge")
	assert.Equal(t, int64(-7740), b.AmountDue(), "more was paid than the bill asks: a credit balance")
	items := b.TaxItems()
	require.Len(t, items, 1)
	assert.Equal(t, int64(9998-6450), items[0].Taxable, "the VAT summary is reversed at the same rate")
	assert.Equal(t, int64(2000-1290), items[0].Tax)
}

func TestApplyCredits_ACurrencyWithOnlyCreditsGetsABillOfItsOwn(t *testing.T) {
	p := december(t)
	usd := rated(1)
	usd.Currency, usd.OrderID = "USD", "o2"
	bills, _ := domain.Select("c1", p, []domain.RatedCharge{usd}, nil, nil, fullyPaid(), now, ids())
	eurA, _ := domain.SettleCredits("c1", []domain.RatedCharge{rated(2)}, []domain.Termination{ended(utc(2026, 12, 20, 0, 0))}, now.Add(time.Hour), newID())
	eurB, _ := domain.SettleCredits("c1", []domain.RatedCharge{rated(3)}, []domain.Termination{ended(utc(2026, 12, 25, 0, 0))}, now, func() string { return "credit-b" })
	credits := []domain.CreditNote{eurA[0], eurB[0]}

	out := domain.ApplyCredits(bills, credits, "c1", p, now, func() string { return "final-bill" })

	require.Len(t, out, 2)
	assert.Equal(t, "EUR", out[0].Currency, "by currency")
	assert.Equal(t, "USD", out[1].Currency)
	assert.Len(t, out[1].Lines, 1, "the dollar bill is untouched")
	final := out[0]
	assert.Equal(t, "final-bill", final.ID)
	assert.Equal(t, "c1", final.BillingAccountID)
	assert.Equal(t, "2026-12", final.Period)
	assert.Equal(t, p.Start, final.PeriodStart)
	assert.Equal(t, domain.StateNew, final.State)
	assert.Equal(t, now, final.BillDate)
	require.Len(t, final.Lines, 2)
	assert.Equal(t, "credit-b", final.Lines[0].CreditNoteID, "the older credit first")
	assert.Equal(t, eurA[0].ID, final.Lines[1].CreditNoteID)
	assert.Equal(t, -(eurA[0].Gross + eurB[0].Gross), final.Gross)
	assert.Equal(t, final.Gross, final.AmountDue(), "a credit-only bill is a negative balance")
	assert.Equal(t, final.Net+final.Tax, final.Gross)

	assert.Empty(t, domain.ApplyCredits(nil, nil, "c1", p, now, ids()), "no credit, no charge: no bill")
}

func TestCreditNotes_IdsOfTiedCreditsAreOrdered(t *testing.T) {
	p := december(t)
	a, _ := domain.SettleCredits("c1", []domain.RatedCharge{rated(1)}, []domain.Termination{ended(utc(2026, 12, 20, 0, 0))}, now, func() string { return "b" })
	b, _ := domain.SettleCredits("c1", []domain.RatedCharge{rated(2)}, []domain.Termination{ended(utc(2026, 12, 20, 0, 0))}, now, func() string { return "a" })
	out := domain.ApplyCredits(nil, []domain.CreditNote{a[0], b[0]}, "c1", p, now, ids())
	require.Len(t, out, 1)
	assert.Equal(t, "a", out[0].Lines[0].CreditNoteID)
	assert.Equal(t, "b", out[0].Lines[1].CreditNoteID)
}

func TestSettleCredits_NamesTheProductWhenTheChargeHasNoDescription(t *testing.T) {
	c := rated(1)
	c.Description = ""
	notes, _ := domain.SettleCredits("c1", []domain.RatedCharge{c}, []domain.Termination{ended(utc(2026, 12, 20, 0, 0))}, now, newID())
	require.Len(t, notes, 1)
	assert.Contains(t, notes[0].Description, "unused days of the product (")
}

func TestApplyBalances_CarriesTheBalanceOntoTheBillOfItsCurrencyAndNothingIsLost(t *testing.T) {
	p := december(t)
	usd := rated(2)
	usd.Currency, usd.OrderID = "USD", "o2"
	bills, _ := domain.Select("c1", p, []domain.RatedCharge{rated(1), usd}, nil, nil, fullyPaid(), now, ids())
	require.Len(t, bills, 2)
	eurDue := bills[0].AmountDue()

	out := domain.ApplyBalances(bills, []domain.CreditBalance{
		{BillID: "old-1", Currency: "EUR", Amount: 500},
		{BillID: "old-2", Currency: "EUR", Amount: 300},
		{BillID: "old-3", Currency: "GBP", Amount: 900},
		{BillID: "zero", Currency: "EUR", Amount: 0},
	})

	require.Len(t, out, 2)
	assert.Equal(t, int64(800), out[0].CarriedCredit)
	assert.Equal(t, []string{"old-1", "old-2"}, out[0].CarriedFrom)
	assert.Equal(t, eurDue-800, out[0].AmountDue())
	assert.Zero(t, out[1].CarriedCredit, "another currency is not touched")
	assert.Empty(t, out[1].CarriedFrom)
	assert.Equal(t, out[0].Gross, bills[0].Gross, "the VAT and totals of the bill do not change")
}

func TestApplyBalances_ABalanceLargerThanTheBillLeavesANegativeAmountDueThatIsCarriedOn(t *testing.T) {
	p := december(t)
	bills, _ := domain.Select("c1", p, []domain.RatedCharge{rated(1)}, nil, nil, fullyPaid(), now, ids())
	bills[0].Prepaid = 0
	due := bills[0].AmountDue()

	out := domain.ApplyBalances(bills, []domain.CreditBalance{{BillID: "old", Currency: "EUR", Amount: due + 1000}})

	assert.Equal(t, int64(-1000), out[0].AmountDue())
	assert.Equal(t, int64(1000), out[0].CreditBalance(), "what remains is a credit balance again")
	assert.Zero(t, domain.Bill{Gross: 10, Prepaid: 4}.CreditBalance(), "a bill that asks money owes nothing")
	assert.Empty(t, domain.ApplyBalances(nil, []domain.CreditBalance{{BillID: "old", Currency: "EUR", Amount: 5}}))
}
