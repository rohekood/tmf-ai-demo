package domain_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/billing-invoicing/internal/core/domain"
)

// checkout is the checkout payments of a run: order o1 was paid by saga-1 with a payment of amount
// cents (already allocated: taken by earlier bills).
func checkout(amount, taken int64) *domain.CheckoutPayments {
	return domain.NewCheckoutPayments(map[string]string{"o1": "saga-1"}, []domain.Payment{
		{ID: "pay-1", CorrelatorID: "saga-1", Status: domain.PaymentDone, Currency: "EUR", Amount: amount},
	}, map[string]int64{"pay-1": taken})
}

func bill(t *testing.T, pay *domain.CheckoutPayments, charges ...domain.RatedCharge) domain.Bill {
	t.Helper()
	bills, held := domain.Select("c1", december(t), charges, nil, nil, pay, now, ids())
	require.Empty(t, held)
	require.Len(t, bills, 1)
	return bills[0]
}

// The payment is the link: the lines of the order are prepaid by what its payment paid, nothing
// else is, and the allocation records which payment paid which bill.
func TestSelect_PrepaysTheRecurringLinesOfAnOrderByItsCheckoutPayment(t *testing.T) {
	b := bill(t, checkout(11998, 0), rated(1), fee(2))

	assert.Equal(t, int64(11998), b.Lines[0].Prepaid)
	assert.Zero(t, b.Lines[1].Prepaid, "the one-time fee is not part of the checkout payment")
	assert.Equal(t, int64(11998), b.Prepaid)
	assert.Equal(t, int64(21780), b.AmountDue())
	assert.Equal(t, domain.StatePartiallyPaid, b.State)
	assert.Equal(t, []domain.Allocation{{
		PaymentID: "pay-1", BillID: b.ID, Kind: domain.AllocCheckout, OrderID: "o1", Currency: "EUR", Amount: 11998, Rounding: 0, AllocatedAt: now,
	}}, b.Allocations)
}

// A recurring charge is the first period only while the payment has not been used up: a charge of a
// later period (Rating records one per cycle once it has cycles) finds nothing left of the payment
// and is billed in full, whatever its type says.
func TestSelect_ALaterPeriodsRecurringChargeIsNotPrepaid(t *testing.T) {
	later := rated(2)
	later.Date = "2026-12-20T08:00:00Z"

	b := bill(t, checkout(11998, 0), rated(1), later)

	assert.Equal(t, int64(11998), b.Lines[0].Prepaid, "the first period, rated first")
	assert.Zero(t, b.Lines[1].Prepaid, "the later period")
	assert.Equal(t, int64(11998), b.AmountDue())
	assert.Equal(t, int64(11998), b.Allocations[0].Amount)

	// What an earlier bill already took of the payment is not paid again.
	b = bill(t, checkout(11998, 11998), rated(1))
	assert.Zero(t, b.Prepaid)
	assert.Empty(t, b.Allocations)
	assert.Equal(t, domain.StateNew, b.State)
	assert.Equal(t, int64(11998), b.AmountDue())
}

// Checkout paid the cart's gross (Pricing rounds VAT per rate over the cart), the charge's gross is
// rounded per line (Rating): a cent apart either way is rounding, and is recorded.
func TestSelect_TheCentBetweenTheCartGrossAndTheLineGrossIsRecorded(t *testing.T) {
	short := bill(t, checkout(11997, 0), rated(1))
	assert.Equal(t, int64(11998), short.Lines[0].Prepaid, "a cent short of the line: the line counts as paid in full")
	assert.Zero(t, short.AmountDue())
	assert.Equal(t, domain.StateSettled, short.State)
	assert.Equal(t, int64(11997), short.Allocations[0].Amount, "the payment is allocated whole")
	assert.Equal(t, int64(1), short.Allocations[0].Rounding, "the cent the bill wrote off is on the allocation")

	over := bill(t, checkout(11999, 0), rated(1))
	assert.Equal(t, int64(11998), over.Lines[0].Prepaid)
	assert.Zero(t, over.AmountDue(), "the extra cent is not credited")
	assert.Equal(t, int64(11999), over.Allocations[0].Amount)
	assert.Equal(t, int64(-1), over.Allocations[0].Rounding, "the cent that stays with the payment")

	// The tolerance is a cent per line of the order: two lines may be two cents apart.
	two := bill(t, checkout(2*11998-2, 0), rated(1), rated(2))
	assert.Zero(t, two.AmountDue())
	assert.Equal(t, int64(2), two.Allocations[0].Rounding)
}

// Beyond rounding the payment decides: a smaller one pays the oldest lines first and leaves the rest
// due, a larger one pays every line and keeps what is left for the order's other lines.
func TestSelect_APaymentBeyondRoundingPaysWhatItCoversAndNoMore(t *testing.T) {
	late := rated(2)
	late.Date = "2026-12-12T08:00:00Z"

	small := bill(t, checkout(5000, 0), rated(1), late)
	assert.Equal(t, int64(5000), small.Lines[0].Prepaid, "the oldest line takes the payment")
	assert.Zero(t, small.Lines[1].Prepaid)
	assert.Equal(t, int64(2*11998-5000), small.AmountDue())
	assert.Equal(t, int64(5000), small.Allocations[0].Amount)
	assert.Zero(t, small.Allocations[0].Rounding)

	large := bill(t, checkout(50000, 0), rated(1))
	assert.Equal(t, int64(11998), large.Prepaid)
	assert.Equal(t, int64(11998), large.Allocations[0].Amount, "only what the lines ask is allocated")
	assert.Zero(t, large.Allocations[0].Rounding)
	assert.Zero(t, large.AmountDue())
}

// A recurring charge with no known payment is held, never billed as unpaid (the customer may have
// paid it) and never called paid; a one-time fee and a free item need no payment.
func TestSelect_HoldsARecurringChargeWhoseCheckoutPaymentIsUnknown(t *testing.T) {
	unknownOrder := rated(1)
	unknownOrder.OrderID = "o9"
	otherCurrency := rated(2)
	otherCurrency.Currency = "USD"
	free := rated(3)
	free.Net, free.Tax, free.Gross = "0.00", "0.00", "0.00"
	free.OrderID = "o9"
	oneTimeOfUnknownOrder := fee(4)
	oneTimeOfUnknownOrder.OrderID = "o9"
	declinedSaga := rated(5)
	declinedSaga.OrderID = "o3"

	pay := domain.NewCheckoutPayments(map[string]string{"o1": "saga-1", "o3": "saga-3"}, []domain.Payment{
		{ID: "pay-1", CorrelatorID: "saga-1", Status: domain.PaymentDone, Currency: "EUR", Amount: 11998},
		{ID: "pay-3", CorrelatorID: "saga-3", Status: "declined", Currency: "EUR", Amount: 11998},
		{ID: "pay-4", CorrelatorID: "saga-1", Status: domain.PaymentDone, Currency: "EUR", Amount: 5, BillID: "b1"},
	}, nil)

	bills, held := domain.Select("c1", december(t), []domain.RatedCharge{unknownOrder, otherCurrency, free, oneTimeOfUnknownOrder, declinedSaga},
		nil, nil, pay, now, ids())

	assert.ElementsMatch(t, []domain.HeldCharge{
		{ChargeID: chargeID(1), Reason: domain.HeldOrderNotRecorded},
		{ChargeID: chargeID(2), Reason: domain.HeldPaymentNotFound},
		{ChargeID: chargeID(5), Reason: domain.HeldPaymentNotFound},
	}, held)
	require.Len(t, bills, 1)
	require.Len(t, bills[0].Lines, 2, "the free item and the one-time fee are billed")
	assert.Equal(t, domain.StateNew, bills[0].State)
	assert.Empty(t, bills[0].Allocations)
}

func TestBillState(t *testing.T) {
	for name, tc := range map[string]struct {
		bill domain.Bill
		want string
	}{
		"nothing paid":                {domain.Bill{Gross: 1000}, domain.StateNew},
		"checkout paid part":          {domain.Bill{Gross: 1000, Prepaid: 400}, domain.StatePartiallyPaid},
		"a later payment paid part":   {domain.Bill{Gross: 1000, Paid: 1}, domain.StatePartiallyPaid},
		"carried credit paid part":    {domain.Bill{Gross: 1000, CarriedCredit: 1}, domain.StatePartiallyPaid},
		"all paid":                    {domain.Bill{Gross: 1000, Prepaid: 600, Paid: 400}, domain.StateSettled},
		"overpaid":                    {domain.Bill{Gross: 1000, Paid: 1500}, domain.StateSettled},
		"owes the customer":           {domain.Bill{Gross: -500}, domain.StateSettled},
		"nothing to pay, nothing due": {domain.Bill{}, domain.StateSettled},
	} {
		assert.Equal(t, tc.want, domain.BillState(tc.bill), name)
	}
	assert.Equal(t, int64(300), domain.Bill{Gross: 1000, Prepaid: 400, Paid: 200, CarriedCredit: 100}.AmountDue(), "later payments reduce the amount due")

	bills := domain.RefreshStates([]domain.Bill{{Gross: 10}, {Gross: 10, Paid: 10}})
	assert.Equal(t, []string{domain.StateNew, domain.StateSettled}, []string{bills[0].State, bills[1].State})
}

func TestLaterAllocation(t *testing.T) {
	at := time.Date(2026, 12, 30, 9, 0, 0, 0, time.FixedZone("x", 3600))
	b := domain.Bill{ID: "b1", BillingAccountID: "c1", Currency: "EUR"}
	p := domain.Payment{ID: "p1", Status: domain.PaymentDone, Currency: "EUR", Amount: 700, BillID: "b1"}

	a, why := domain.LaterAllocation("c1", p, b, true, at)
	assert.Empty(t, why)
	assert.Equal(t, domain.Allocation{PaymentID: "p1", BillID: "b1", Kind: domain.AllocBill, Currency: "EUR", Amount: 700, AllocatedAt: at.UTC()}, a)
	assert.Equal(t, time.UTC, a.AllocatedAt.Location())

	_, why = domain.LaterAllocation("c1", p, domain.Bill{}, false, at)
	assert.Equal(t, domain.SkippedBillNotFound, why)
	_, why = domain.LaterAllocation("c2", p, b, true, at)
	assert.Equal(t, domain.SkippedOtherAccount, why, "a payment of one customer never pays another's bill")
	p.Currency = "USD"
	_, why = domain.LaterAllocation("c1", p, b, true, at)
	assert.Equal(t, domain.SkippedCurrencyMismatch, why)
}

func TestPayment_IsLater(t *testing.T) {
	assert.True(t, domain.Payment{Status: domain.PaymentDone, BillID: "b"}.IsLater())
	assert.False(t, domain.Payment{Status: domain.PaymentDone}.IsLater(), "the checkout payment names no bill")
	for _, status := range []string{"declined", "voided", "refunded"} {
		assert.False(t, domain.Payment{Status: status, BillID: "b"}.IsLater(), status)
	}
}

func TestOrderCompletedEvent_Validate(t *testing.T) {
	ok := domain.OrderCompletedEvent{SagaID: "s", OrderID: "o", CustomerID: "c"}
	require.NoError(t, ok.Validate())
	for name, mut := range map[string]func(*domain.OrderCompletedEvent){
		"no saga":       func(e *domain.OrderCompletedEvent) { e.SagaID = " " },
		"no order":      func(e *domain.OrderCompletedEvent) { e.OrderID = "" },
		"no customer":   func(e *domain.OrderCompletedEvent) { e.CustomerID = "" },
		"long customer": func(e *domain.OrderCompletedEvent) { e.CustomerID = strings.Repeat("c", 129) },
		"long saga":     func(e *domain.OrderCompletedEvent) { e.SagaID = strings.Repeat("s", 256) },
		"long order":    func(e *domain.OrderCompletedEvent) { e.OrderID = strings.Repeat("o", 256) },
	} {
		bad := ok
		mut(&bad)
		assert.ErrorIs(t, bad.Validate(), domain.ErrInvalidEvent, name)
	}
}

// A payment that names a bill pays that bill: it is never the checkout payment of an order, even if
// its key happens to equal a saga id.
func TestSelect_APaymentThatNamesABillIsNotACheckoutPayment(t *testing.T) {
	pay := domain.NewCheckoutPayments(map[string]string{"o1": "saga-1"}, []domain.Payment{
		{ID: "pay-b", CorrelatorID: "saga-1", Status: domain.PaymentDone, Currency: "EUR", Amount: 100000, BillID: "b1"},
	}, nil)

	bills, held := domain.Select("c1", december(t), []domain.RatedCharge{rated(1)}, nil, nil, pay, now, ids())

	assert.Empty(t, bills)
	assert.Equal(t, []domain.HeldCharge{{ChargeID: chargeID(1), Reason: domain.HeldPaymentNotFound}}, held)
}
