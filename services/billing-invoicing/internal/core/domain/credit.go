package domain

import (
	"fmt"
	"math/big"
	"sort"
	"time"
)

// Credit note states. A credit note is issued when the termination is settled and applied when a
// bill carries it as a negative line.
const (
	CreditIssued  = "issued"
	CreditApplied = "applied"
)

// day is the unit of the pro-rata: a UTC calendar day. UTC has no daylight saving, so a day is
// exactly 24 hours and the day count never depends on a server's local zone.
const day = 24 * time.Hour

// CreditNote is the credit of the unused days of the period a customer started when the product
// ended part-way through it (owner decision 2026-12-28: pro-rata credit on the next bill). Its
// amounts are the credited amounts, positive; the bill line that applies it is negative. It is
// linked to the charge it credits (ChargeID, the id of the original invoice line's charge in Rating)
// and carries the VAT rate of that charge, never the catalog's rate of today.
type CreditNote struct {
	ID               string
	BillingAccountID string
	ChargeID         string
	OrderID          string
	ItemID           string
	OfferingID       string
	// TerminationOrderID is the order that ended the product.
	TerminationOrderID string
	Description        string
	Currency           string
	TerminatedAt       time.Time
	// PeriodStart and PeriodEnd are the credited period, [start, end) in UTC dates.
	PeriodStart  time.Time
	PeriodEnd    time.Time
	DaysInPeriod int
	UnusedDays   int
	TaxRate      string
	Net          int64
	Tax          int64
	Gross        int64
	// ChargeGross is the gross of the credited charge, for the record.
	ChargeGross int64
	State       string
	// AppliedBillID is the bill that carries the credit as a line, empty until it is applied.
	AppliedBillID string
	// OriginalBillID is the bill that invoiced the credited charge, empty while that charge is on
	// no bill (read from the ledger, never stored).
	OriginalBillID string
	IssuedAt       time.Time
}

// ChargePeriod is the period a recurring charge paid for: it starts on the UTC calendar date the
// charge was rated and lasts one calendar month, and ends on the same day of the next month, or on
// that month's last day when it is shorter (31 Jan -> 28 Feb). Rating records no period (it has no
// billing cycles): every recurring price of the catalog is monthly (a "price per month"), and the
// charge is the first period, rated when the order completed.
func ChargePeriod(ratedAt time.Time) (start, end time.Time) {
	y, m, d := ratedAt.UTC().Date()
	start = time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	firstOfNext := time.Date(y, m+1, 1, 0, 0, 0, 0, time.UTC)
	if last := firstOfNext.AddDate(0, 1, -1).Day(); d > last {
		d = last
	}
	return start, time.Date(firstOfNext.Year(), firstOfNext.Month(), d, 0, 0, 0, 0, time.UTC)
}

// UnusedDays counts, in whole UTC days, the days of the period [start, end) the customer did not
// use: the days after the day the product ended. The day of the termination counts as used in full
// (a started day is a used day, nothing is credited for part of a day), so a product ended on the
// last day of the period has no unused day, and one ended before the period began has all of it.
// It returns the days of the period and the unused ones (0 to days).
func UnusedDays(start, end, terminatedAt time.Time) (days, unused int) {
	days = int(end.Sub(start) / day)
	y, m, d := terminatedAt.UTC().Date()
	used := int(time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Sub(start)/day) + 1
	switch {
	case used < 0:
		used = 0
	case used > days:
		used = days
	}
	return days, days - used
}

// ProRata is amount x unused/days in minor units, rounded half up to the minor unit (whole cents:
// Rating rounds its VAT half a cent up too). The integer math is exact: no float is involved.
func ProRata(amount int64, unused, days int) int64 {
	n := new(big.Int).Mul(big.NewInt(amount), big.NewInt(int64(unused)))
	n.Mul(n, big.NewInt(2))
	n.Add(n, big.NewInt(int64(days)))
	return n.Div(n, big.NewInt(2*int64(days))).Int64()
}

// creditTax reverses the VAT of the credited net at the charge's own rate (the rate Rating took
// from the catalog when it rated the charge), rounded half a cent up like Rating, and never more
// than the VAT the charge carried.
func creditTax(net int64, rate string, chargeTax int64) int64 {
	r, _ := new(big.Rat).SetString(rate) // a Line's rate was validated and formatted by classify
	r.Mul(r, big.NewRat(net, 1))
	r.Add(r, big.NewRat(1, 2))
	tax := new(big.Int).Div(r.Num(), r.Denom()).Int64()
	return min(tax, chargeTax)
}

// newCreditNote credits the unused days of the recurring line l (a charge rated before the end of
// t); ok is false when there is nothing to credit (every day used, or the amounts round to zero).
func newCreditNote(accountID, currency string, l Line, t Termination, now time.Time, id string) (CreditNote, bool) {
	start, end := ChargePeriod(l.RatedAt)
	days, unused := UnusedDays(start, end, t.At)
	if unused == 0 {
		return CreditNote{}, false
	}
	net := ProRata(l.Net, unused, days)
	tax := creditTax(net, l.TaxRate, l.Tax)
	if net+tax == 0 {
		return CreditNote{}, false
	}
	return CreditNote{
		ID: id, BillingAccountID: accountID, ChargeID: l.ChargeID, OrderID: l.OrderID, ItemID: l.ItemID, OfferingID: l.OfferingID,
		TerminationOrderID: t.TerminationOrderID, Currency: currency, TerminatedAt: t.At.UTC(),
		Description: fmt.Sprintf("Credit for %d of %d unused days of %s (%s to %s)", unused, days, nameOf(l), start.Format("2006-01-02"),
			end.AddDate(0, 0, -1).Format("2006-01-02")),
		PeriodStart: start, PeriodEnd: end, DaysInPeriod: days, UnusedDays: unused, TaxRate: l.TaxRate,
		Net: net, Tax: tax, Gross: net + tax, ChargeGross: l.Gross, State: CreditIssued, IssuedAt: now.UTC(),
	}, true
}

func nameOf(l Line) string {
	if l.Description != "" {
		return l.Description
	}
	return "the product"
}

// Matches reports whether the charge is a charge of the terminated order item, whenever it was rated.
func (t Termination) Matches(rc RatedCharge) bool {
	return rc.OrderID == t.OrderID && (rc.ItemID == t.ItemKey || rc.ItemID == "#"+t.ItemKey)
}

// SettleCredits credits the ended products whose credit is not settled yet. For each such
// termination it looks for the recurring charges of the item rated before the end: if there is one
// the termination is settled (settled), with a credit note when the unused days are worth
// something (notes); if Rating has none yet (it books the charge when the order completes, which
// can lag behind a very quick termination), or its charge cannot be read, the termination stays
// unsettled and the next run tries again. A charge rated at or after the end is never credited: it
// is held and not invoiced (the first period is booked at the order, before any termination).
func SettleCredits(accountID string, charges []RatedCharge, ended []Termination, now time.Time, newID func() string) (notes []CreditNote, settled []Termination) {
	for _, t := range ended {
		if t.CreditSettled {
			continue
		}
		found := false
		for _, rc := range charges {
			if rc.Type != TypeRecurring || !t.Matches(rc) {
				continue
			}
			b, reason := classify(rc)
			if reason != "" || !b.line.RatedAt.Before(t.At) {
				continue
			}
			found = true
			if n, ok := newCreditNote(accountID, b.currency, b.line, t, now, newID()); ok {
				notes = append(notes, n)
			}
		}
		if found {
			settled = append(settled, t)
		}
	}
	return notes, settled
}

// creditLine is the negative line that applies a credit note to a bill.
func creditLine(c CreditNote) Line {
	return Line{
		CreditNoteID: c.ID, Type: TypeCredit, Description: c.Description, OrderID: c.OrderID, ItemID: c.ItemID,
		OfferingID: c.OfferingID, Quantity: 1, Net: -c.Net, TaxRate: c.TaxRate, Tax: -c.Tax, Gross: -c.Gross, RatedAt: c.IssuedAt,
	}
}

// ApplyCredits puts the credit notes on the bills of the run as negative lines, each on the bill of
// its currency (after the charges); a currency with credits and no charges gets a bill of its own
// (the customer's last bill, with a negative balance). A credit is applied whole: when it is worth
// more than the charges of the bill the amount due is negative (a credit balance) and nothing is
// carried over. The bills are returned by currency.
func ApplyCredits(bills []Bill, credits []CreditNote, accountID string, p Period, now time.Time, newID func() string) []Bill {
	byCurrency := map[string]*Bill{}
	for i := range bills {
		byCurrency[bills[i].Currency] = &bills[i]
	}
	sort.SliceStable(credits, func(i, j int) bool {
		if !credits[i].IssuedAt.Equal(credits[j].IssuedAt) {
			return credits[i].IssuedAt.Before(credits[j].IssuedAt)
		}
		return credits[i].ID < credits[j].ID
	})
	for _, c := range credits {
		b, ok := byCurrency[c.Currency]
		if !ok {
			b = &Bill{
				ID: newID(), BillingAccountID: accountID, Period: p.Label, PeriodStart: p.Start, PeriodEnd: p.End,
				Currency: c.Currency, State: StateNew, BillDate: now.UTC(),
			}
			byCurrency[c.Currency] = b
		}
		l := creditLine(c)
		b.Lines = append(b.Lines, l)
		b.Net += l.Net
		b.Tax += l.Tax
		b.Gross += l.Gross
	}
	out := make([]Bill, 0, len(byCurrency))
	for _, b := range byCurrency {
		out = append(out, *b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Currency < out[j].Currency })
	return out
}

// CreditBalance is the credit balance of an earlier bill that no later bill has taken over yet:
// Amount (positive, in cents) is what that bill owes the customer.
type CreditBalance struct {
	BillID   string
	Currency string
	Amount   int64
}

// ApplyBalances carries the credit balances of earlier bills onto the bills of the run, each on the
// bill of its currency: the balance is account credit that offsets the next bill. A balance is
// taken over whole; if it outweighs the bill the new bill's amount due is negative again and that
// balance is carried on by a later run, so no balance is ever lost. A currency with no bill in the
// run takes nothing (a run never makes a bill just to carry a balance): the balance stays open on
// its bill. The balances must be in the order they should be listed.
func ApplyBalances(bills []Bill, balances []CreditBalance) []Bill {
	for i := range bills {
		for _, bal := range balances {
			if bal.Currency != bills[i].Currency || bal.Amount <= 0 {
				continue
			}
			bills[i].CarriedCredit += bal.Amount
			bills[i].CarriedFrom = append(bills[i].CarriedFrom, bal.BillID)
		}
	}
	return bills
}
