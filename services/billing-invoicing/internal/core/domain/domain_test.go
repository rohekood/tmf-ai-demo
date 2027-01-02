package domain_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/billing-invoicing/internal/core/domain"
)

var now = time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

func december(t *testing.T) domain.Period {
	t.Helper()
	p, err := domain.ParsePeriod("2026-12", now)
	require.NoError(t, err)
	return p
}

func ids() func() string {
	n := 0
	return func() string { n++; return fmt.Sprintf("bill-%d", n) }
}

// chargeID is a fixed charge id, so the order of lines that tie on their time is known.
func chargeID(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

// rated is a recurring charge of 2 x 49.99 net at 20% VAT, rated on 2026-12-10.
func rated(n int) domain.RatedCharge {
	return domain.RatedCharge{
		ID: chargeID(n), Type: domain.TypeRecurring, Date: "2026-12-10T08:00:00Z", Currency: "EUR",
		Net: "99.98", Tax: "20.00", Gross: "119.98", TaxRate: "0.2", Description: "order o1 item i1",
		OrderID: "o1", ItemID: "i1", OfferingID: "off-1", Quantity: "2",
	}
}

// fullyPaid is a checkout that paid far more than any test charge: order o1 in euro (saga-1) and
// order o2 in dollar (saga-2), so every recurring charge is known to have been paid in full.
func fullyPaid() *domain.CheckoutPayments {
	return domain.NewCheckoutPayments(map[string]string{"o1": "saga-1", "o2": "saga-2"}, []domain.Payment{
		{ID: "pay-1", CorrelatorID: "saga-1", Status: domain.PaymentDone, Currency: "EUR", Amount: 100_000_000},
		{ID: "pay-2", CorrelatorID: "saga-2", Status: domain.PaymentDone, Currency: "USD", Amount: 100_000_000},
	}, nil)
}

func fee(n int) domain.RatedCharge {
	c := rated(n)
	c.Type, c.Net, c.Tax, c.Gross, c.TaxRate = domain.TypeOneTime, "198.00", "19.80", "217.80", "0.10"
	return c
}

func TestValidAccountID(t *testing.T) {
	assert.True(t, domain.ValidAccountID("c1"))
	assert.False(t, domain.ValidAccountID(""))
	assert.False(t, domain.ValidAccountID(string(make([]byte, 129))))
	assert.True(t, domain.ValidAccountID(string(make([]byte, 128))))
}

func TestParsePeriod(t *testing.T) {
	p, err := domain.ParsePeriod("", now)
	require.NoError(t, err)
	assert.Equal(t, "2026-12", p.Label, "the default is the month of now")
	assert.Equal(t, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), p.Start)
	assert.Equal(t, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), p.End)

	p, err = domain.ParsePeriod("2026-11", now)
	require.NoError(t, err)
	assert.Equal(t, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), p.End)

	for _, bad := range []string{"2026-1", "2026-13", "december", "2026-12-01", " 2026-12", "2027-01"} {
		_, err := domain.ParsePeriod(bad, now)
		assert.ErrorIs(t, err, domain.ErrInvalidRequest, bad)
	}
}

func TestSelect_BuildsOneBillPerCurrencyWithSummedLines(t *testing.T) {
	usd := rated(3)
	usd.Currency, usd.OrderID = "USD", "o2"
	// The charges come newest first (as Rating lists them); the fee is a line of its own.
	early := rated(2)
	early.Date = "2026-12-02T08:00:00Z"

	bills, held := domain.Select("c1", december(t), []domain.RatedCharge{fee(1), usd, rated(4), early}, nil, nil, fullyPaid(), now, ids())

	assert.Empty(t, held)
	require.Len(t, bills, 2)
	eur, usdBill := bills[0], bills[1]
	assert.Equal(t, "EUR", eur.Currency, "bills come in currency order")
	assert.Equal(t, "USD", usdBill.Currency)
	assert.Equal(t, "bill-1", eur.ID)
	assert.Equal(t, "bill-2", usdBill.ID)
	assert.Equal(t, "c1", eur.BillingAccountID)
	assert.Equal(t, "2026-12", eur.Period)
	assert.Equal(t, december(t).Start, eur.PeriodStart)
	assert.Equal(t, december(t).End, eur.PeriodEnd)
	assert.Equal(t, domain.StatePartiallyPaid, eur.State, "the recurring lines are paid, the one-time fee is not")
	assert.Equal(t, now, eur.BillDate)
	assert.Equal(t, int64(9998*2+19800), eur.Net)
	assert.Equal(t, int64(2000*2+1980), eur.Tax)
	assert.Equal(t, int64(11998*2+21780), eur.Gross)
	assert.Equal(t, int64(11998*2), eur.Prepaid, "the two recurring lines were paid at checkout, the one-time fee was not")
	assert.Equal(t, int64(21780), eur.AmountDue(), "only the one-time fee gross is still owed")

	require.Len(t, eur.Lines, 3)
	assert.Equal(t, chargeID(2), eur.Lines[0].ChargeID, "oldest first")
	assert.Equal(t, chargeID(1), eur.Lines[1].ChargeID, "ties by charge id")
	assert.Equal(t, chargeID(4), eur.Lines[2].ChargeID)
	assert.Equal(t, domain.Line{
		ChargeID: chargeID(1), Type: domain.TypeOneTime, Description: "order o1 item i1", OrderID: "o1", ItemID: "i1",
		OfferingID: "off-1", Quantity: 2, Net: 19800, TaxRate: "0.1000", Tax: 1980, Gross: 21780,
		RatedAt: time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC),
	}, eur.Lines[1], "the one-time fee is a separate line with its own VAT, owed in full (nothing prepaid)")
	assert.Equal(t, eur.Lines[0].Gross, eur.Lines[0].Prepaid, "a recurring line shows the whole gross as paid at checkout")
	assert.Equal(t, domain.TypeRecurring, eur.Lines[0].Type)
	require.Len(t, usdBill.Lines, 1)
}

func TestSelect_SkipsWhatIsNotForThisBill(t *testing.T) {
	billedByRating := rated(1)
	billedByRating.IsBilled = true
	onABill := rated(2)
	late := rated(3)
	late.Date = "2027-01-01T00:00:00Z"
	lastSecond := rated(4)
	lastSecond.Date = "2026-12-31T23:59:59Z"
	keep := rated(5)

	bills, held := domain.Select("c1", december(t), []domain.RatedCharge{billedByRating, onABill, late, lastSecond, keep},
		map[string]bool{chargeID(2): true}, nil, fullyPaid(), now, ids())

	assert.Empty(t, held, "charges for another bill are not mentioned")
	require.Len(t, bills, 1)
	require.Len(t, bills[0].Lines, 2)
	assert.Equal(t, chargeID(4), bills[0].Lines[1].ChargeID, "a charge of the period's last second is in it")
	assert.Equal(t, chargeID(5), bills[0].Lines[0].ChargeID)

	none, held := domain.Select("c1", december(t), nil, nil, nil, fullyPaid(), now, ids())
	assert.Empty(t, none)
	assert.Empty(t, held)
}

func TestSelect_HoldsWhatCannotBeBilledHonestly(t *testing.T) {
	with := func(n int, f func(*domain.RatedCharge)) domain.RatedCharge {
		c := rated(n)
		f(&c)
		return c
	}
	unknown := map[string]func(*domain.RatedCharge){
		"no rate": func(c *domain.RatedCharge) { c.TaxRate = ""; c.Tax = "" },
	}
	malformed := map[string]func(*domain.RatedCharge){
		"id":              func(c *domain.RatedCharge) { c.ID = "not-a-uuid" },
		"type":            func(c *domain.RatedCharge) { c.Type = "usage" },
		"date":            func(c *domain.RatedCharge) { c.Date = "yesterday" },
		"currency":        func(c *domain.RatedCharge) { c.Currency = "eur" },
		"currency length": func(c *domain.RatedCharge) { c.Currency = "EURO" },
		"rate":            func(c *domain.RatedCharge) { c.TaxRate = "abc" },
		"negative rate":   func(c *domain.RatedCharge) { c.TaxRate = "-0.1" },
		"rate above one":  func(c *domain.RatedCharge) { c.TaxRate = "1.5" },
		"quantity":        func(c *domain.RatedCharge) { c.Quantity = "two" },
		"zero quantity":   func(c *domain.RatedCharge) { c.Quantity = "0" },
		"no net":          func(c *domain.RatedCharge) { c.Net = "" },
		"negative net":    func(c *domain.RatedCharge) { c.Net = "-1" },
		"fraction cents":  func(c *domain.RatedCharge) { c.Net = "99.985"; c.Gross = "119.985" },
		"huge":            func(c *domain.RatedCharge) { c.Net = "99999999999999999999"; c.Gross = c.Net },
		"no tax amount":   func(c *domain.RatedCharge) { c.Tax = "" },
		"no gross":        func(c *domain.RatedCharge) { c.Gross = "" },
		"gross mismatch":  func(c *domain.RatedCharge) { c.Gross = "120.00" },
	}
	n := 0
	var charges []domain.RatedCharge
	want := map[string]string{}
	for _, f := range unknown {
		n++
		charges = append(charges, with(n, f))
		want[chargeID(n)] = domain.HeldTaxRateUnknown
	}
	for _, f := range malformed {
		n++
		c := with(n, f)
		want[c.ID] = domain.HeldMalformed
		charges = append(charges, c)
	}
	// A real 0% rate is a rate: billed with no VAT, never held.
	zero := rated(100)
	zero.TaxRate, zero.Tax, zero.Net, zero.Gross = "0", "0.00", "50.00", "50.00"
	charges = append(charges, zero)

	bills, held := domain.Select("c1", december(t), charges, nil, nil, fullyPaid(), now, ids())

	got := map[string]string{}
	for _, h := range held {
		got[h.ChargeID] = h.Reason
	}
	assert.Equal(t, want, got)
	require.Len(t, bills, 1)
	require.Len(t, bills[0].Lines, 1)
	assert.Equal(t, "0.0000", bills[0].Lines[0].TaxRate)
	assert.Equal(t, int64(5000), bills[0].Gross)
}

func TestBill_TaxItemsGroupLinesByRate(t *testing.T) {
	bill := domain.Bill{Lines: []domain.Line{
		{TaxRate: "0.2000", Net: 1000, Tax: 200},
		{TaxRate: "0.1000", Net: 500, Tax: 50},
		{TaxRate: "0.2000", Net: 2000, Tax: 400},
	}}
	assert.Equal(t, []domain.TaxItem{
		{Rate: "0.1000", Taxable: 500, Tax: 50},
		{Rate: "0.2000", Taxable: 3000, Tax: 600},
	}, bill.TaxItems())
	assert.Empty(t, domain.Bill{}.TaxItems())
}

func TestFormatMinor(t *testing.T) {
	for minor, want := range map[int64]string{0: "0.00", 5: "0.05", 10: "0.10", 295: "2.95", 1200: "12.00", 100000: "1000.00", -5: "-0.05", -150: "-1.50", -12345: "-123.45"} {
		assert.Equal(t, want, domain.FormatMinor(minor), want)
	}
}

// taxed is a one-time charge of the given net and VAT (cents, as Rating rounded it) at a rate.
func taxed(n int, rate string, net, tax int64) domain.RatedCharge {
	c := fee(n)
	c.TaxRate, c.Net, c.Tax, c.Gross = rate, domain.FormatMinor(net), domain.FormatMinor(tax), domain.FormatMinor(net+tax)
	return c
}

// The bill's tax is the sum of the lines' tax, each rounded by Rating (TMF678 CustomerBill.taxItem
// and AppliedCustomerBillingRate.appliedTax), never the rate applied again to the summed net: the
// two differ by a cent when per-line rounding and per-bill rounding disagree.
func TestSelect_BillTaxIsTheSumOfTheLineTaxNotTheRateOnTheSummedNet(t *testing.T) {
	cases := map[string]struct {
		lines     []domain.RatedCharge
		net, tax  int64
		rateOnNet int64 // what the rate on the summed net would round to: the cent the bill does not use
	}{
		"each line rounds up": {
			// 0.05 x 10% = 0.005 -> 0.01 (half a cent up), twice; 10% of the 0.10 total is 0.01.
			lines: []domain.RatedCharge{taxed(1, "0.10", 5, 1), taxed(2, "0.10", 5, 1)},
			net:   10, tax: 2, rateOnNet: 1,
		},
		"each line rounds down": {
			// 0.04 x 10% = 0.004 -> 0.00, twice; 10% of the 0.08 total is 0.008 -> 0.01.
			lines: []domain.RatedCharge{taxed(1, "0.10", 4, 0), taxed(2, "0.10", 4, 0)},
			net:   8, tax: 0, rateOnNet: 1,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			bills, held := domain.Select("c1", december(t), tc.lines, nil, nil, fullyPaid(), now, ids())
			require.Empty(t, held)
			require.Len(t, bills, 1)
			b := bills[0]
			assert.Equal(t, tc.net, b.Net)
			assert.Equal(t, tc.tax, b.Tax, "the bill's tax is the per-line sum")
			assert.Equal(t, tc.net+tc.tax, b.Gross)
			assert.Equal(t, []domain.TaxItem{{Rate: "0.1000", Taxable: tc.net, Tax: tc.tax}}, b.TaxItems(),
				"taxItem agrees with the bill's tax, so the document adds up")
			assert.NotEqual(t, tc.rateOnNet, b.Tax, "the case is one where the two roundings differ")
		})
	}
}

// A bill whose every line is recurring was paid at checkout in full: nothing is due, so TMF678
// calls it settled from the start (decision: no wait for the payment allocation).
func TestSelect_FullyPrepaidBillIsSettledWithNothingDue(t *testing.T) {
	bills, held := domain.Select("c1", december(t), []domain.RatedCharge{rated(1), rated(2)}, nil, nil, fullyPaid(), now, ids())
	require.Empty(t, held)
	require.Len(t, bills, 1)
	b := bills[0]
	assert.Equal(t, int64(11998*2), b.Gross)
	assert.Equal(t, b.Gross, b.Prepaid)
	assert.Zero(t, b.AmountDue())
	assert.Equal(t, domain.StateSettled, b.State)
	assert.Zero(t, b.CreditBalance(), "nothing is owed to the customer either")
}

// The cart gross Pricing charged (VAT rounded once per rate over the summed net) and the sum of
// Rating's per-line gross (VAT rounded per line) differ by cents; whatever the checkout paid
// within RoundingBound of the lines, the recurring lines of the bill count as paid and the bill
// settles, and one cent beyond the bound does not. The sweep covers many carts and both directions.
func TestSelect_CartGrossAndPerLineGrossStayWithinTheRoundingBound(t *testing.T) {
	const rateBp = 1000 // 10%
	round := func(net int64) int64 { return (net*rateBp + 5000) / 10000 }
	seed := uint64(7)
	next := func(n uint64) int64 {
		seed = seed*6364136223846793005 + 1442695040888963407
		return int64((seed >> 33) % n)
	}
	differed := 0
	for i := 0; i < 300; i++ {
		k := 1 + int(next(8))
		var charges []domain.RatedCharge
		var netSum, lineGross int64
		for j := 0; j < k; j++ {
			net := 1 + next(400) // small nets make the half cent frequent
			c := rated(j + 1)
			c.TaxRate, c.Quantity = "0.10", "1"
			c.Net, c.Tax, c.Gross = domain.FormatMinor(net), domain.FormatMinor(round(net)), domain.FormatMinor(net+round(net))
			charges = append(charges, c)
			netSum += net
			lineGross += net + round(net)
		}
		cartGross := netSum + round(netSum)
		if cartGross != lineGross {
			differed++
		}
		pay := func(amount int64) *domain.CheckoutPayments {
			return domain.NewCheckoutPayments(map[string]string{"o1": "saga-1"}, []domain.Payment{
				{ID: "pay-1", CorrelatorID: "saga-1", Status: domain.PaymentDone, Currency: "EUR", Amount: amount},
			}, nil)
		}
		bills, held := domain.Select("c1", december(t), charges, nil, nil, pay(cartGross), now, ids())
		require.Empty(t, held, "cart %d", i)
		require.Len(t, bills, 1)
		b := bills[0]
		bound := domain.RoundingBound(b.Lines)
		diff := lineGross - cartGross
		if diff < 0 {
			diff = -diff
		}
		assert.LessOrEqual(t, diff, bound, "cart %d: per-line gross drifted from the cart gross by more than the bound", i)
		assert.Equal(t, lineGross, b.Prepaid, "cart %d: every recurring line counts as paid", i)
		assert.Equal(t, domain.StateSettled, b.State, "cart %d", i)
		assert.Zero(t, b.AmountDue(), "cart %d", i)
	}
	assert.Positive(t, differed, "the sweep must contain carts whose two roundings differ, or it proves nothing")
}
