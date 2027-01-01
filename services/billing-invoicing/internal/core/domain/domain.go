// Package domain is the model of Billing and Invoicing: the customer bills a bill run builds from
// the charges Rating recorded on a billing account. It has no dependency on the database, the
// broker or HTTP.
//
// The service prices and taxes nothing. Rating already multiplied, rounded and applied the VAT rate
// of each charge's catalog tax category; a bill line is that charge as it is, and a bill's totals
// are the sums of its lines. A charge whose VAT rate is not known is never billed with a guessed
// rate (and never as 0%): it is held back and reported (HeldCharge).
package domain

import (
	"errors"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Errors the adapters map: ErrNotFound is a 404, ErrInvalidRequest a 400 and ErrChargesUnavailable
// a 502 (Rating, the source of the charges, could not be read).
var (
	ErrNotFound           = errors.New("not found")
	ErrInvalidRequest     = errors.New("invalid request")
	ErrChargesUnavailable = errors.New("charges unavailable")
)

// Charge types, as Rating records them. The one-time fee is a separate line.
const (
	TypeRecurring = "recurring"
	TypeOneTime   = "oneTime"
	// TypeCredit is the negative line that applies a credit note to a bill (credit.go).
	TypeCredit = "credit"
)

// StateNew is the state of a bill that was just generated (TMF678 CustomerBill.state).
const StateNew = "new"

// Why a charge is held back from a bill.
const (
	HeldTaxRateUnknown = "taxRateUnknown"
	HeldMalformed      = "malformedCharge"
)

// Outcomes of a bill run.
const (
	RunCreated       = "created"
	RunAlreadyBilled = "alreadyBilled"
	RunNothingToBill = "nothingToBill"
)

// MaxAccountIDLen bounds the opaque billing account id read from a request or a query string.
const MaxAccountIDLen = 128

// ValidAccountID reports whether id can name a billing account: not empty, not too long.
func ValidAccountID(id string) bool { return id != "" && len(id) <= MaxAccountIDLen }

// RatedCharge is a charge as Rating's read API shows it (TMF678 AppliedCustomerBillingRate): amounts
// are decimal text as received, TaxRate is empty when Rating has no rate for the charge.
type RatedCharge struct {
	ID          string
	Type        string
	Date        string
	IsBilled    bool
	Currency    string
	Net         string
	Tax         string
	Gross       string
	TaxRate     string
	Description string
	OrderID     string
	ItemID      string
	OfferingID  string
	Quantity    string
}

// HeldCharge is a charge a bill run did not bill, and why (Held* constants).
type HeldCharge struct {
	ChargeID string
	Reason   string
}

// Line is one line of a bill: one charge. Amounts are in cents; TaxRate is the VAT rate of the
// charge as a fraction with four decimals ("0.2000").
type Line struct {
	// ChargeID is Rating's id of the charge; empty on a credit line, which has CreditNoteID instead.
	ChargeID string
	// CreditNoteID is the credit note a credit line applies; empty on a charge line.
	CreditNoteID string
	Type         string
	Description  string
	OrderID      string
	ItemID       string
	OfferingID   string
	Quantity     int64
	Net          int64
	TaxRate      string
	Tax          int64
	Gross        int64
	// Prepaid is the part of Gross the checkout payment of the line's order paid (see
	// CheckoutPayments): the recurring line of the first period, nothing of the one-time fee or of a
	// later period.
	Prepaid int64
	RatedAt time.Time
}

// Bill is a TMF678 CustomerBill of a billing account for one period and one currency.
type Bill struct {
	ID               string
	BillingAccountID string
	// Period is the calendar month in UTC, "2026-12".
	Period      string
	PeriodStart time.Time
	PeriodEnd   time.Time
	Currency    string
	Net         int64
	Tax         int64
	Gross       int64
	// Prepaid is the sum of the lines' Prepaid: what checkout already collected.
	Prepaid int64
	// Paid is what later payments (naming this bill) paid: the sum of its bill allocations.
	Paid int64
	// Allocations are the checkout allocations of the bill, set when the run makes it (a later
	// allocation is stored on its own, Paid and the state follow).
	Allocations []Allocation
	// CarriedCredit is the credit balance of earlier bills this bill takes over (account credit,
	// owner decision 2026-12-28): money the customer already paid that offsets this bill.
	CarriedCredit int64
	// CarriedFrom are the earlier bills whose credit balance this bill takes over; CarriedTo is the
	// later bill that took over this bill's credit balance (empty while it is still open).
	CarriedFrom []string
	CarriedTo   string
	State       string
	BillDate    time.Time
	Lines       []Line
	// Collection is how the charge of the bill went (nil for a bill that was not read with it).
	Collection *Collection
	// Dunning is the overdue record of the bill (nil while it never was overdue, or when the bill
	// was not read with it).
	Dunning *DunningRecord
}

// AmountDue is what the bill still asks the customer to pay: the gross less what was paid at
// checkout, less what later payments paid and less the credit balance carried in from earlier bills
// (TMF678 amountDue and remainingAmount). It is negative when the bill owes the customer: a credit
// balance.
func (b Bill) AmountDue() int64 { return b.Gross - b.Prepaid - b.Paid - b.CarriedCredit }

// CreditBalance is what the bill owes the customer (the negated amount due), zero otherwise. It
// stays on the customer's account and offsets a later bill until the customer is paid it back.
func (b Bill) CreditBalance() int64 {
	if due := b.AmountDue(); due < 0 {
		return -due
	}
	return 0
}

// FormatMinor writes an amount in cents as a decimal with two fraction digits ("12.05", "-0.50"),
// never a float. The totals of a bill that carries credits can be negative.
func FormatMinor(minor int64) string {
	sign := ""
	if minor < 0 {
		sign, minor = "-", -minor
	}
	frac := minor % 100
	pad := ""
	if frac < 10 {
		pad = "0"
	}
	return sign + strconv.FormatInt(minor/100, 10) + "." + pad + strconv.FormatInt(frac, 10)
}

// TaxItem is the VAT of a bill at one rate: the net amount it was charged on and the tax.
type TaxItem struct {
	Rate    string
	Taxable int64
	Tax     int64
}

// TaxItems groups the lines of the bill by VAT rate, lowest rate first.
func (b Bill) TaxItems() []TaxItem {
	byRate := map[string]*TaxItem{}
	var out []*TaxItem
	for _, l := range b.Lines {
		ti, ok := byRate[l.TaxRate]
		if !ok {
			ti = &TaxItem{Rate: l.TaxRate}
			byRate[l.TaxRate] = ti
			out = append(out, ti)
		}
		ti.Taxable += l.Net
		ti.Tax += l.Tax
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Rate < out[j].Rate })
	items := make([]TaxItem, len(out))
	for i, ti := range out {
		items[i] = *ti
	}
	return items
}

// BillRunResult is what a bill run did: its outcome (Run* constants), the bills of the period (the
// ones it created, or the ones that already existed), the charges it held back and the cents the
// bills wrote off as checkout rounding (WriteOffs of Bills).
type BillRunResult struct {
	Period     string
	State      string
	Bills      []Bill
	Held       []HeldCharge
	WrittenOff []WriteOff
}

// Period is a billing period: a calendar month in UTC, [Start, End).
type Period struct {
	Label string
	Start time.Time
	End   time.Time
}

// ParsePeriod parses a period "YYYY-MM"; empty means the month of now. A month that has not begun
// is refused: nothing can be billed for it yet.
func ParsePeriod(raw string, now time.Time) (Period, error) {
	start := time.Date(now.UTC().Year(), now.UTC().Month(), 1, 0, 0, 0, 0, time.UTC)
	if raw != "" {
		var err error
		if start, err = time.Parse("2006-01", raw); err != nil || start.Format("2006-01") != raw {
			return Period{}, ErrInvalidRequest
		}
		if start.After(now) {
			return Period{}, ErrInvalidRequest
		}
	}
	return Period{Label: start.Format("2006-01"), Start: start, End: start.AddDate(0, 1, 0)}, nil
}

// billable is a charge that can go on a bill.
type billable struct {
	line     Line
	currency string
}

// Select splits the charges of a billing account for a bill run of period p: the ones to bill, as
// bills (one per currency, lines oldest first), and the ones held back. A charge Rating marks as
// billed, and one rated after the end of the period, is for another bill and is not mentioned. A
// charge with an unknown VAT rate, or one that cannot be read, is held, never billed on a guess.
// alreadyBilled is the set of charge ids on a bill of this service: those are not billed again. A
// charge of a product that ended (ended) and rated at or after its end is held back, never billed.
// A recurring charge whose checkout payment is not known (pay) is held back too: it is the first
// period checkout may already have collected, so it is neither billed nor called paid on a guess.
// The recurring lines of an order are then prepaid by that order's checkout payment (pay).
func Select(accountID string, p Period, charges []RatedCharge, alreadyBilled map[string]bool, ended []Termination, pay *CheckoutPayments, now time.Time, newID func() string) (bills []Bill, held []HeldCharge) {
	byCurrency := map[string][]Line{}
	for _, rc := range charges {
		if rc.IsBilled || alreadyBilled[rc.ID] {
			continue
		}
		b, reason := classify(rc)
		if reason != "" {
			held = append(held, HeldCharge{ChargeID: rc.ID, Reason: reason})
			continue
		}
		if !b.line.RatedAt.Before(p.End) {
			continue
		}
		if terminated(ended, rc, b.line.RatedAt) {
			held = append(held, HeldCharge{ChargeID: rc.ID, Reason: HeldProductTerminated})
			continue
		}
		if reason := pay.holdReason(b.line, b.currency); reason != "" {
			held = append(held, HeldCharge{ChargeID: rc.ID, Reason: reason})
			continue
		}
		byCurrency[b.currency] = append(byCurrency[b.currency], b.line)
	}
	currencies := make([]string, 0, len(byCurrency))
	for c := range byCurrency {
		currencies = append(currencies, c)
	}
	sort.Strings(currencies)
	for _, cur := range currencies {
		lines := byCurrency[cur]
		sort.Slice(lines, func(i, j int) bool {
			if !lines[i].RatedAt.Equal(lines[j].RatedAt) {
				return lines[i].RatedAt.Before(lines[j].RatedAt)
			}
			return lines[i].ChargeID < lines[j].ChargeID
		})
		bill := Bill{
			ID: newID(), BillingAccountID: accountID, Period: p.Label, PeriodStart: p.Start, PeriodEnd: p.End,
			Currency: cur, State: StateNew, BillDate: now.UTC(), Lines: lines,
		}
		for _, l := range lines {
			bill.Net += l.Net
			bill.Tax += l.Tax
			bill.Gross += l.Gross
		}
		pay.allocate(&bill)
		bill.State = BillState(bill)
		bills = append(bills, bill)
	}
	return bills, held
}

// classify reads a charge into a bill line, or says why it cannot be billed.
func classify(rc RatedCharge) (billable, string) {
	var b billable
	l := &b.line
	if _, err := uuid.Parse(rc.ID); err != nil || (rc.Type != TypeRecurring && rc.Type != TypeOneTime) {
		return b, HeldMalformed
	}
	at, err := time.Parse(time.RFC3339, rc.Date)
	if err != nil || len(rc.Currency) != 3 || strings.ToUpper(rc.Currency) != rc.Currency {
		return b, HeldMalformed
	}
	if rc.TaxRate == "" {
		return b, HeldTaxRateUnknown
	}
	rate, rateOK := new(big.Rat).SetString(rc.TaxRate)
	qty, qtyErr := strconv.ParseInt(rc.Quantity, 10, 64)
	net, netOK := cents(rc.Net)
	tax, taxOK := cents(rc.Tax)
	gross, grossOK := cents(rc.Gross)
	if !rateOK || rate.Sign() < 0 || rate.Cmp(big.NewRat(1, 1)) > 0 || qtyErr != nil || qty <= 0 ||
		!netOK || !taxOK || !grossOK || gross != net+tax {
		return b, HeldMalformed
	}
	*l = Line{
		ChargeID: rc.ID, Type: rc.Type, Description: rc.Description, OrderID: rc.OrderID, ItemID: rc.ItemID,
		OfferingID: rc.OfferingID, Quantity: qty, Net: net, TaxRate: rate.FloatString(4), Tax: tax, Gross: gross,
		RatedAt: at.UTC(),
	}
	b.currency = rc.Currency
	return b, ""
}

// cents converts a decimal amount text to cents; ok is false for text that is no non-negative
// amount of whole cents.
func cents(s string) (int64, bool) {
	r, ok := new(big.Rat).SetString(s)
	if !ok || r.Sign() < 0 {
		return 0, false
	}
	r.Mul(r, big.NewRat(100, 1))
	if !r.IsInt() || !r.Num().IsInt64() {
		return 0, false
	}
	return r.Num().Int64(), true
}

func terminated(ended []Termination, rc RatedCharge, ratedAt time.Time) bool {
	for _, t := range ended {
		if t.Covers(rc, ratedAt) {
			return true
		}
	}
	return false
}
