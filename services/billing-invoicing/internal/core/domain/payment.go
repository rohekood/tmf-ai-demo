package domain

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// ErrPaymentsUnavailable is a 502: Account Payment, the source of the payments, could not be read.
// A bill run that cannot tell what was paid bills nothing: it would either bill money already paid
// or call a bill paid on a guess.
var ErrPaymentsUnavailable = errors.New("payments unavailable")

// Bill states (TMF678 CustomerBill.state): what has been paid decides them (BillState).
const (
	StatePartiallyPaid = "partiallyPaid"
	StateSettled       = "settled"
)

// Why a recurring charge is held back from a bill run because what was paid for it is not known:
// billing it as unpaid could bill the customer twice, and calling it paid would be a guess. The
// next run bills it once the order or the payment is known.
const (
	// HeldOrderNotRecorded: the order's completion event (the only place Billing learns which
	// checkout saga paid for the order) has not been consumed yet.
	HeldOrderNotRecorded = "orderNotRecorded"
	// HeldPaymentNotFound: the order's checkout saga has no captured payment of this currency on the
	// customer's billing account in Account Payment.
	HeldPaymentNotFound = "checkoutPaymentNotFound"
)

// Why a later payment was not allocated to the bill it names.
const (
	SkippedBillNotFound     = "billNotFound"
	SkippedOtherAccount     = "billOfAnotherAccount"
	SkippedCurrencyMismatch = "currencyMismatch"
)

// PaymentDone is the status of a captured payment in Account Payment (TMF676): the only status that
// is money received. A declined, voided or refunded payment is not allocated.
const PaymentDone = "done"

// PaymentDeclined is the status of a payment the gateway refused: no money was taken.
const PaymentDeclined = "declined"

// The statuses of a payment that was captured and then undone: voided (the saga that took it was
// compensated) or refunded (its money was given back). Account Payment shows them in the payment
// list Billing already reads, so a reversal needs no event of its own (see ReversedStatus).
const (
	PaymentVoided   = "voided"
	PaymentRefunded = "refunded"
)

// Allocation kinds: a checkout payment is allocated to the first bill of its order's recurring
// lines, a later payment to the bill its payment item names.
const (
	AllocCheckout = "checkout"
	AllocBill     = "bill"
)

// Payment is a payment of the customer's billing account as Account Payment (TMF676) shows it.
type Payment struct {
	ID string
	// CorrelatorID is the payment's idempotency key: the checkout saga's id for the checkout payment.
	CorrelatorID string
	Status       string
	Currency     string
	// Amount is in cents.
	Amount int64
	// BillID is the customer bill the payment names as the one it pays (its payment item); empty for
	// the checkout payment and any payment that names none.
	BillID string
}

// Allocation is a payment (or part of one) applied to a bill: the link the bill keeps to the money
// that paid it. Amount is what it takes off the bill's amount due, so the Amounts of a bill's
// checkout allocations always add up to the bill's Prepaid. A checkout allocation's Rounding is the
// cent difference between the gross of the order's recurring lines that payment covered and what
// the payment still had, when it is within rounding (see CheckoutPayments): positive when the
// lines' gross is more than the payment (the bill treats the lines as paid in full and the cents
// are written off), negative when the payment is more (the cents stay with the payment, they are
// not credited). Zero otherwise. The payment is used up by Consumed, not by Amount.
type Allocation struct {
	PaymentID   string
	BillID      string
	Kind        string
	OrderID     string
	Currency    string
	Amount      int64
	Rounding    int64
	AllocatedAt time.Time
	// ReversedAt and ReversedStatus are when and why a later payment's allocation was taken off the
	// bill again: the payment was voided or refunded. Zero and empty while the allocation stands.
	ReversedAt     time.Time
	ReversedStatus string
}

// Reversed reports whether the allocation was taken off its bill again.
func (a Allocation) Reversed() bool { return !a.ReversedAt.IsZero() }

// CreditShrink is how much of a bill's credit balance went away when its amount due moved from
// oldDue to newDue (a payment taken off it): the credit is the negated amount due while negative,
// and it is what the bill's later carrier took over, so the carrier's carried credit shrinks by it.
func CreditShrink(oldDue, newDue int64) int64 {
	return max(0, -oldDue) - max(0, -newDue)
}

// Consumed is what the allocation used of its payment: the amount it took off the bill plus the
// cents of rounding the payment had over (or less the cents the bill wrote off). A payment is used
// up by what it consumed, so the cents of a negative rounding are not left to prepay a later bill.
func (a Allocation) Consumed() int64 { return a.Amount - a.Rounding }

// RoundingBound is the most the gross of the recurring lines of one order can differ from the
// cart's gross that paid for them, and so the cents a bill may write off or leave with the payment.
// Pricing rounds the VAT once per rate over the cart and Rating rounds it per line: the lines of
// one rate (k of them) are off by half a cent each at most, and the cart by half a cent, so by at
// most (k+1)/2 whole cents; the rates add up. Beyond it the difference is a real one (a line missing
// from the bill, a different payment) and the payment decides.
func RoundingBound(lines []Line) int64 {
	perRate := map[string]int64{}
	for _, l := range lines {
		perRate[l.TaxRate]++
	}
	var bound int64
	for _, k := range perRate {
		bound += (k + 1) / 2
	}
	return bound
}

// WriteOff is what a bill wrote off of an order's recurring lines because the checkout payment was
// a few cents short of them (rounding, see Allocation).
type WriteOff struct {
	BillID    string
	PaymentID string
	OrderID   string
	Currency  string
	Amount    int64
}

// WriteOffs lists what the bills wrote off: the positive rounding of each checkout allocation.
func WriteOffs(bills []Bill) []WriteOff {
	var out []WriteOff
	for _, b := range bills {
		for _, a := range b.Allocations {
			if a.Kind == AllocCheckout && a.Rounding > 0 {
				out = append(out, WriteOff{BillID: b.ID, PaymentID: a.PaymentID, OrderID: a.OrderID, Currency: b.Currency, Amount: a.Rounding})
			}
		}
	}
	return out
}

// Skipped is a payment that names a bill it cannot be allocated to, and why (Skipped* constants).
type Skipped struct {
	PaymentID string
	Reason    string
}

// AllocationResult is what allocating the later payments of a billing account did.
type AllocationResult struct {
	Allocated []Allocation
	Skipped   []Skipped
	// Reversed are the allocations taken off their bills because Account Payment voided or
	// refunded the payment (BillID is the bill that held the money, not necessarily the one named).
	Reversed []Allocation
}

// OrderCompletedEvent is evt.order.management.completed (docs/interfaces/order-management.json): the
// only thing Billing reads from it is which checkout saga (the idempotency key of the checkout
// payment in Account Payment) paid for which order of which customer.
type OrderCompletedEvent struct {
	SagaID     string
	OrderID    string
	CustomerID string
}

// Validate refuses an event that can never be recorded: no saga, no order or no customer.
func (e OrderCompletedEvent) Validate() error {
	if strings.TrimSpace(e.SagaID) == "" || strings.TrimSpace(e.OrderID) == "" || !ValidAccountID(e.CustomerID) ||
		len(e.SagaID) > 255 || len(e.OrderID) > 255 {
		return fmt.Errorf("%w: an order completed event needs a sagaId, an orderId and a customerId", ErrInvalidEvent)
	}
	return nil
}

// CheckoutPayments is what a bill run knows about how the account's orders were paid at checkout:
// the saga of each order (from evt.order.management.completed), the account's payments (from
// Account Payment) and how much of each payment earlier bills already took. It is consumed as the
// run allocates, so build one per run.
type CheckoutPayments struct {
	sagaOf    map[string]string
	bySaga    map[string]Payment
	allocated map[string]int64
}

// NewCheckoutPayments indexes the checkout payments: the captured payments that name no bill, by
// their saga (correlator). sagaOf maps an order id to the saga that paid for it; allocated is what
// earlier bills took of each payment id (not modified).
func NewCheckoutPayments(sagaOf map[string]string, payments []Payment, allocated map[string]int64) *CheckoutPayments {
	c := &CheckoutPayments{sagaOf: sagaOf, bySaga: map[string]Payment{}, allocated: map[string]int64{}}
	for _, p := range payments {
		if p.Status == PaymentDone && p.BillID == "" {
			c.bySaga[p.CorrelatorID] = p
		}
	}
	for id, n := range allocated {
		c.allocated[id] = n
	}
	return c
}

// paymentOf is the checkout payment of an order in the currency.
func (c *CheckoutPayments) paymentOf(orderID, currency string) (Payment, bool) {
	p, ok := c.bySaga[c.sagaOf[orderID]]
	return p, ok && p.Currency == currency
}

// holdReason is why the charge cannot be billed yet because its payment is unknown, or "". Only a
// recurring charge worth money needs a payment: the one-time fee is not part of the checkout
// payment, and a free item (gross 0) was never charged.
func (c *CheckoutPayments) holdReason(l Line, currency string) string {
	if l.Type != TypeRecurring || l.Gross <= 0 {
		return ""
	}
	if _, ok := c.sagaOf[l.OrderID]; !ok {
		return HeldOrderNotRecorded
	}
	if _, ok := c.paymentOf(l.OrderID, currency); !ok {
		return HeldPaymentNotFound
	}
	return ""
}

// allocate applies the checkout payments to the recurring lines of the bill, order by order, oldest
// line first: a line is prepaid by what its order's payment still has left. A payment is the cart's
// gross of the first period and pays the first period's lines only: recurring charges of later
// periods find the payment used up and are billed in full. The cart gross (Pricing rounds the VAT
// per rate over the cart) and the lines' gross (Rating rounds per line) can differ by a few cents:
// within RoundingBound, the lines count as paid in full and the cents are the allocation's
// Rounding (the Amount is what the lines asked, so Amounts add up to Prepaid); beyond it, a smaller payment pays the oldest lines first and a larger one pays all the lines and
// keeps the rest for the order's other lines (a charge held back, a later bill).
func (c *CheckoutPayments) allocate(b *Bill) {
	var orders []string
	lines := map[string][]int{}
	for i, l := range b.Lines {
		if l.Type != TypeRecurring || l.Gross <= 0 {
			continue
		}
		if _, seen := lines[l.OrderID]; !seen {
			orders = append(orders, l.OrderID)
		}
		lines[l.OrderID] = append(lines[l.OrderID], i)
	}
	sort.Strings(orders)
	for _, order := range orders {
		// Select held every line whose order has no payment, so the order of a line has one.
		p, _ := c.paymentOf(order, b.Currency)
		remaining := p.Amount - c.allocated[p.ID]
		if remaining <= 0 {
			continue
		}
		var gross int64
		orderLines := make([]Line, len(lines[order]))
		for n, i := range lines[order] {
			gross += b.Lines[i].Gross
			orderLines[n] = b.Lines[i]
		}
		diff, tolerance := gross-remaining, RoundingBound(orderLines)
		a := Allocation{PaymentID: p.ID, BillID: b.ID, Kind: AllocCheckout, OrderID: order, Currency: b.Currency, AllocatedAt: b.BillDate}
		left := remaining
		switch {
		case diff >= -tolerance && diff <= tolerance:
			a.Amount, a.Rounding = gross, diff
			left = gross
		case diff > 0:
			a.Amount = remaining
		default:
			a.Amount = gross
		}
		for _, i := range lines[order] {
			l := &b.Lines[i]
			l.Prepaid = min(l.Gross, left)
			left -= l.Prepaid
			b.Prepaid += l.Prepaid
		}
		c.allocated[p.ID] += a.Consumed()
		b.Allocations = append(b.Allocations, a)
	}
}

// LaterAllocation allocates a later payment (one that names its bill) to the bill: the whole
// payment, whatever the bill still asks (a payment above the amount due leaves a negative amount
// due, which is account credit like any other: carried to the next bill, refunded on request
// only). found says whether the bill exists. It returns the reason the payment cannot be allocated
// (Skipped* constants) or "".
func LaterAllocation(accountID string, p Payment, b Bill, found bool, now time.Time) (Allocation, string) {
	switch {
	case !found:
		return Allocation{}, SkippedBillNotFound
	case b.BillingAccountID != accountID:
		return Allocation{}, SkippedOtherAccount
	case b.Currency != p.Currency:
		return Allocation{}, SkippedCurrencyMismatch
	}
	return Allocation{PaymentID: p.ID, BillID: b.ID, Kind: AllocBill, Currency: b.Currency, Amount: p.Amount, AllocatedAt: now.UTC()}, ""
}

// IsLater reports whether the payment is one to allocate to a bill by its reference: captured, and
// naming a bill.
func (p Payment) IsLater() bool { return p.Status == PaymentDone && p.BillID != "" }

// IsReversed reports whether the payment names a bill and was captured and then undone (voided or
// refunded): if Billing allocated it, the allocation is taken off the bill again.
func (p Payment) IsReversed() bool {
	return p.BillID != "" && (p.Status == PaymentVoided || p.Status == PaymentRefunded)
}

// BillState is the state of a bill by what was paid: new while nothing has, partiallyPaid while
// something has (at checkout, by a later payment, or by credit carried from earlier bills) and
// something is still due, settled when nothing is due any more (also a bill that owes the customer).
func BillState(b Bill) string {
	switch {
	case b.AmountDue() <= 0:
		return StateSettled
	case b.Prepaid+b.Paid+b.CarriedCredit > 0:
		return StatePartiallyPaid
	}
	return StateNew
}

// RefreshStates sets the state of every bill from what was paid on it.
func RefreshStates(bills []Bill) []Bill {
	for i := range bills {
		bills[i].State = BillState(bills[i])
	}
	return bills
}
