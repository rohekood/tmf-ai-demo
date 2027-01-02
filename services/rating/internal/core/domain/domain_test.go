package domain_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/rating/internal/core/domain"
)

var now = time.Date(2026, 12, 25, 10, 0, 0, 0, time.FixedZone("x", 3600))

func event(items string) domain.OrderEvent {
	return domain.OrderEvent{OrderID: uuid.NewString(), CustomerID: "cust-1", Items: json.RawMessage(items)}
}

// strip makes charges comparable: the id is random, the rating time is checked on its own.
func strip(cs []domain.Charge) []domain.Charge {
	out := make([]domain.Charge, len(cs))
	for i, c := range cs {
		out[i] = c
		out[i].ID, out[i].OrderID, out[i].RatedAt = "", "", time.Time{}
	}
	return out
}

func TestOrderEvent_Validate(t *testing.T) {
	assert.NoError(t, event("[]").Validate())
	assert.NoError(t, domain.OrderEvent{OrderID: uuid.NewString()}.Validate(), "no customer is for the use case to skip")
	assert.ErrorIs(t, domain.OrderEvent{OrderID: "nope"}.Validate(), domain.ErrInvalidEvent)
	assert.ErrorIs(t, domain.OrderEvent{OrderID: uuid.NewString(), CustomerID: strings.Repeat("c", 129)}.Validate(), domain.ErrInvalidEvent)
	assert.NoError(t, domain.OrderEvent{OrderID: uuid.NewString(), CustomerID: strings.Repeat("c", 128)}.Validate())
}

func TestValidCustomerID(t *testing.T) {
	assert.False(t, domain.ValidCustomerID(""))
	assert.True(t, domain.ValidCustomerID("c"))
	assert.True(t, domain.ValidCustomerID(strings.Repeat("c", 128)))
	assert.False(t, domain.ValidCustomerID(strings.Repeat("c", 129)))
}

// The recurring price is the net unit price (after the tier discount and campaigns) Pricing
// answered; the charge is that times the quantity, with the VAT of the price's rate. The fee is a
// separate line with its own VAT, taken as Pricing priced it.
func TestRate_RecurringAndOneTimeAreSeparateLines(t *testing.T) {
	e := event(`[{"id":"i1","offeringId":"off-1","quantity":2,"currency":"EUR","itemPrice":[
		{"priceType":"recurring","unitPrice":49.99,"currency":"EUR","taxRate":0.2},
		{"priceType":"oneTime","unitPrice":99,"currency":"EUR","taxRate":0.1,"netAmount":198,"taxAmount":19.8}]}]`)

	got, err := domain.Rate(e, now)

	require.NoError(t, err)
	assert.Equal(t, []domain.Charge{
		{CustomerID: "cust-1", ItemKey: "i1", OfferingID: "off-1", Type: "recurring", Quantity: 2, UnitAmount: 4999,
			Net: 9998, TaxRate: "0.2000", Tax: 2000, Gross: 11998, Currency: "EUR"},
		{CustomerID: "cust-1", ItemKey: "i1", OfferingID: "off-1", Type: "oneTime", Quantity: 2, UnitAmount: 9900,
			Net: 19800, TaxRate: "0.1000", Tax: 1980, Gross: 21780, Currency: "EUR"},
	}, strip(got))
	for _, c := range got {
		_, err := uuid.Parse(c.ID)
		assert.NoError(t, err)
		assert.Equal(t, e.OrderID, c.OrderID)
		assert.Equal(t, now.UTC(), c.RatedAt)
		assert.False(t, c.Billed)
	}
	assert.NotEqual(t, got[0].ID, got[1].ID)
}

// The charge VAT is round(net x rate), a half cent going up: 0.35 net at 10% is 0.035 -> 0.04, and
// 1.15 at 10% is 0.115 -> 0.12 (binary floats hold both a hair low). Mutating the rounding
// (floor, banker's) changes these.
func TestRate_RoundsTaxHalfAwayFromZero(t *testing.T) {
	for _, tc := range []struct {
		unit, rate string
		qty        int
		wantTax    int64
	}{
		{"0.35", "0.1", 1, 4},
		{"1.15", "0.1", 1, 12},
		{"0.34", "0.1", 1, 3},
		{"10.00", "0.14", 1, 140},
		{"19.99", "0.2", 3, 1199}, // 59.97 x 0.2 = 11.994
		{"0.10", "0", 5, 0},
		{"5.00", "1", 1, 500},
	} {
		got, err := domain.Rate(event(`[{"id":"i","quantity":`+itoa(tc.qty)+`,"itemPrice":[{"priceType":"recurring","unitPrice":`+tc.unit+`,"currency":"EUR","taxRate":`+tc.rate+`}]}]`), now)
		require.NoError(t, err, tc.unit)
		require.Len(t, got, 1)
		assert.Equal(t, tc.wantTax, got[0].Tax, "%s x %d at %s", tc.unit, tc.qty, tc.rate)
		assert.Equal(t, got[0].Net+got[0].Tax, got[0].Gross)
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestRate_UnitPriceIsRoundedToCents(t *testing.T) {
	got, err := domain.Rate(event(`[{"id":"i","itemPrice":[{"priceType":"recurring","unitPrice":15.995,"currency":"EUR","taxRate":0}]}]`), now)
	require.NoError(t, err)
	assert.EqualValues(t, 1600, got[0].UnitAmount)
	assert.EqualValues(t, 1, got[0].Quantity, "an item without a quantity is one")
}

func TestRate_WhatHasNoChargeIsSkipped(t *testing.T) {
	for name, items := range map[string]string{
		"no items":                 `[]`,
		"no itemPrice":             `[{"id":"i"}]`,
		"free recurring":           `[{"id":"i","itemPrice":[{"priceType":"recurring","unitPrice":0,"currency":"EUR","taxRate":0.2}]}]`,
		"recurring rounds to zero": `[{"id":"i","itemPrice":[{"priceType":"recurring","unitPrice":0.004,"currency":"EUR","taxRate":0.2}]}]`,
		"zero fee":                 `[{"id":"i","itemPrice":[{"priceType":"oneTime","unitPrice":0,"currency":"EUR","taxRate":0.2,"netAmount":0,"taxAmount":0}]}]`,
		// A free entry has no charge, so it needs no VAT rate (a pre-migration cart's free line must not block its order).
		"free recurring without taxRate":   `[{"id":"i","itemPrice":[{"priceType":"recurring","unitPrice":0,"currency":"EUR"}]}]`,
		"free recurring with null taxRate": `[{"id":"i","itemPrice":[{"priceType":"recurring","unitPrice":0,"currency":"EUR","taxRate":null}]}]`,
		"rounds to zero without taxRate":   `[{"id":"i","itemPrice":[{"priceType":"recurring","unitPrice":0.004,"currency":"EUR"}]}]`,
		"zero fee without taxRate":         `[{"id":"i","itemPrice":[{"priceType":"oneTime","unitPrice":0,"currency":"EUR","netAmount":0,"taxAmount":0}]}]`,
	} {
		got, err := domain.Rate(event(items), now)
		require.NoError(t, err, name)
		assert.Empty(t, got, name)
	}
	got, err := domain.Rate(domain.OrderEvent{OrderID: uuid.NewString()}, now)
	require.NoError(t, err)
	assert.Empty(t, got, "an event without items")
}

// A free recurring price next to a fee still charges the fee.
func TestRate_FeeWithAFreeRecurringPrice(t *testing.T) {
	got, err := domain.Rate(event(`[{"id":"i","itemPrice":[
		{"priceType":"recurring","unitPrice":0,"currency":"EUR","taxRate":0.2},
		{"priceType":"oneTime","unitPrice":10,"currency":"EUR","taxRate":0.2,"netAmount":10,"taxAmount":2}]}]`), now)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "oneTime", got[0].Type)
	assert.EqualValues(t, 1200, got[0].Gross)
}

func TestRate_ItemKeyIsTheIdOrThePosition(t *testing.T) {
	price := `"itemPrice":[{"priceType":"recurring","unitPrice":1,"currency":"EUR","taxRate":0}]`
	got, err := domain.Rate(event(`[{`+price+`},{"id":"b",`+price+`},{`+price+`}]`), now)
	require.NoError(t, err)
	require.Len(t, got, 3)
	assert.Equal(t, []string{"#0", "b", "#2"}, []string{got[0].ItemKey, got[1].ItemKey, got[2].ItemKey})
}

func TestRate_CurrencyComesFromTheEntryElseTheItem(t *testing.T) {
	got, err := domain.Rate(event(`[{"id":"i","currency":"SEK","itemPrice":[
		{"priceType":"RECURRING","unitPrice":1,"taxRate":0},
		{"priceType":"oneTime","unitPrice":1,"currency":"NOK","taxRate":0,"netAmount":1,"taxAmount":0}]}]`), now)
	require.NoError(t, err)
	assert.Equal(t, []string{"SEK", "NOK"}, []string{got[0].Currency, got[1].Currency}, "the priceType is matched in any letter case")
}

func TestRate_RefusesAnOrderThatCannotBeRated(t *testing.T) {
	rec := func(fields string) string {
		return `[{"id":"i","itemPrice":[{"priceType":"recurring",` + fields + `}]}]`
	}
	fee := func(fields string) string {
		return `[{"id":"i","itemPrice":[{"priceType":"oneTime","currency":"EUR","taxRate":0.2,` + fields + `}]}]`
	}
	for name, items := range map[string]string{
		"not a list":          `{"id":"i"}`,
		"not json items":      `"x"`,
		"quantity zero":       `[{"id":"i","quantity":0,"itemPrice":[]}]`,
		"quantity negative":   `[{"id":"i","quantity":-1}]`,
		"quantity fractional": `[{"id":"i","quantity":1.5}]`,
		"quantity too large":  `[{"id":"i","quantity":1000001}]`,
		"duplicate item id":   `[{"id":"i"},{"id":"i"}]`,
		"item id too long":    `[{"id":"` + strings.Repeat("x", 256) + `"}]`,
		"no currency":         rec(`"unitPrice":1,"taxRate":0`),
		"long currency":       rec(`"unitPrice":1,"currency":"EURO","taxRate":0`),
		"lower case currency": rec(`"unitPrice":1,"currency":"eur","taxRate":0`),
		"no unit price":       rec(`"currency":"EUR","taxRate":0`),
		"no tax rate":         rec(`"unitPrice":1,"currency":"EUR"`),
		"negative price":      rec(`"unitPrice":-1,"currency":"EUR","taxRate":0`),
		"price too large":     rec(`"unitPrice":10000000000,"currency":"EUR","taxRate":0`),
		"amount too large":    `[{"id":"i","quantity":2,"itemPrice":[{"priceType":"recurring","unitPrice":600000000,"currency":"EUR","taxRate":0}]}]`,
		"gross too large":     rec(`"unitPrice":999999999.99,"currency":"EUR","taxRate":0.5`),
		"tax rate negative":   rec(`"unitPrice":1,"currency":"EUR","taxRate":-0.1`),
		"tax rate above one":  rec(`"unitPrice":1,"currency":"EUR","taxRate":1.01`),
		"fee without net":     fee(`"unitPrice":1,"taxAmount":0.2`),
		"fee without tax":     fee(`"unitPrice":1,"netAmount":1`),
		"fee with a bad net":  fee(`"unitPrice":1,"netAmount":-1,"taxAmount":0`),
		"fee with a bad tax":  fee(`"unitPrice":1,"netAmount":1,"taxAmount":-1`),
		"fee gross too large": fee(`"unitPrice":1,"netAmount":999999999.99,"taxAmount":1`),
	} {
		got, err := domain.Rate(event(items), now)
		assert.ErrorIs(t, err, domain.ErrInvalidEvent, name)
		assert.Nil(t, got, name)
	}
}

// A recurring entry without taxRate means the rate is unknown (an item priced before the cart's
// migration 000006, or an order started from a quote): the order is refused, to be dead-lettered.
// A real 0% rate is a rate: the charge is stored with no VAT. The two must never be confused.
func TestRate_AbsentTaxRateIsRefusedButARealZeroIsRated(t *testing.T) {
	got, err := domain.Rate(event(`[{"id":"i","itemPrice":[{"priceType":"recurring","unitPrice":50,"currency":"EUR"}]}]`), now)
	assert.ErrorIs(t, err, domain.ErrInvalidEvent, "absent taxRate")
	assert.Nil(t, got)
	_, err = domain.Rate(event(`[{"id":"i","itemPrice":[{"priceType":"recurring","unitPrice":50,"currency":"EUR","taxRate":null}]}]`), now)
	assert.ErrorIs(t, err, domain.ErrInvalidEvent, "null taxRate")

	got, err = domain.Rate(event(`[{"id":"i","itemPrice":[{"priceType":"recurring","unitPrice":50,"currency":"EUR","taxRate":0}]}]`), now)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.EqualValues(t, 5000, got[0].Net)
	assert.EqualValues(t, 0, got[0].Tax)
	assert.EqualValues(t, 5000, got[0].Gross)
	assert.Equal(t, "0.0000", got[0].TaxRate)
}

// One bad item refuses the whole order: nothing of it is rated.
func TestRate_NeverHalfRatesAnOrder(t *testing.T) {
	got, err := domain.Rate(event(`[{"id":"ok","itemPrice":[{"priceType":"recurring","unitPrice":1,"currency":"EUR","taxRate":0}]},{"id":"bad","quantity":0}]`), now)
	assert.ErrorIs(t, err, domain.ErrInvalidEvent)
	assert.Nil(t, got)
}

// The largest legal amount is accepted, one cent more is not.
func TestRate_AmountLimit(t *testing.T) {
	got, err := domain.Rate(event(`[{"id":"i","itemPrice":[{"priceType":"recurring","unitPrice":999999999.99,"currency":"EUR","taxRate":0}]}]`), now)
	require.NoError(t, err)
	assert.Equal(t, domain.MaxMinor, got[0].Gross)
	_, err = domain.Rate(event(`[{"id":"i","itemPrice":[{"priceType":"recurring","unitPrice":1000000000,"currency":"EUR","taxRate":0}]}]`), now)
	assert.ErrorIs(t, err, domain.ErrInvalidEvent)
}

// The limit is on the gross: a fee whose net is the maximum and whose tax adds one cent is refused,
// one cent less is accepted.
func TestRate_GrossLimitIsExact(t *testing.T) {
	fee := func(net string) string {
		return `[{"id":"i","itemPrice":[{"priceType":"oneTime","unitPrice":1,"currency":"EUR","taxRate":0,"netAmount":` + net + `,"taxAmount":0.01}]}]`
	}
	_, err := domain.Rate(event(fee("999999999.99")), now)
	assert.ErrorIs(t, err, domain.ErrInvalidEvent)
	got, err := domain.Rate(event(fee("999999999.98")), now)
	require.NoError(t, err)
	assert.Equal(t, domain.MaxMinor, got[0].Gross)
}

// Only a free entry may omit taxRate: a charge without a rate is refused, whatever the type, and a
// rate that is present is validated even on a free entry.
func TestRate_TaxRateIsOptionalOnlyWhenThereIsNoCharge(t *testing.T) {
	for name, items := range map[string]string{
		"fee with net but no rate":      `[{"id":"i","itemPrice":[{"priceType":"oneTime","unitPrice":0,"currency":"EUR","netAmount":5,"taxAmount":1}]}]`,
		"free recurring bad rate":       `[{"id":"i","itemPrice":[{"priceType":"recurring","unitPrice":0,"currency":"EUR","taxRate":2}]}]`,
		"free recurring no unit price":  `[{"id":"i","itemPrice":[{"priceType":"recurring","currency":"EUR"}]}]`,
		"max quantity of the max price": `[{"id":"i","quantity":1000000,"itemPrice":[{"priceType":"recurring","unitPrice":999999999.99,"currency":"EUR","taxRate":0.2}]}]`,
	} {
		got, err := domain.Rate(event(items), now)
		assert.ErrorIs(t, err, domain.ErrInvalidEvent, name)
		assert.Nil(t, got, name)
	}
	// A free line does not hide the charged one next to it.
	got, err := domain.Rate(event(`[{"id":"free","itemPrice":[{"priceType":"recurring","unitPrice":0,"currency":"EUR"}]},
		{"id":"paid","itemPrice":[{"priceType":"recurring","unitPrice":10,"currency":"EUR","taxRate":0.2}]}]`), now)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "paid", got[0].ItemKey)
	assert.EqualValues(t, 1200, got[0].Gross)
}

const unratedOrder = `[
	{"id":"i-1","offeringId":"o1","quantity":2,"itemPrice":[
		{"priceType":"recurring","unitPrice":10,"currency":"EUR"},
		{"priceType":"oneTime","unitPrice":5,"currency":"EUR","taxRate":0.1,"netAmount":5,"taxAmount":0.5}]},
	{"offeringId":"o2","itemPrice":[{"priceType":"recurring","unitPrice":3,"currency":"EUR","taxRate":null}]}]`

func TestWithTaxRates_FillsTheRecurringEntryAndTheOrderIsThenRated(t *testing.T) {
	_, err := domain.Rate(event(unratedOrder), now)
	require.ErrorIs(t, err, domain.ErrInvalidEvent, "without the rates the order is refused, as in the dead letter queue")

	items, err := domain.WithTaxRates(json.RawMessage(unratedOrder), map[string]json.Number{"i-1": "0.24", "#1": "0"})
	require.NoError(t, err)

	charges, err := domain.Rate(event(string(items)), now)
	require.NoError(t, err)
	require.Len(t, charges, 3)
	assert.Equal(t, domain.TypeRecurring, charges[0].Type)
	assert.Equal(t, "0.2400", charges[0].TaxRate)
	assert.EqualValues(t, 480, charges[0].Tax, "20.00 x 24%")
	assert.Equal(t, domain.TypeOneTime, charges[1].Type)
	assert.Equal(t, "0.1000", charges[1].TaxRate, "the fee's own rate is untouched")
	assert.Equal(t, "#1", charges[2].ItemKey, "an item without an id is keyed by position")
	assert.Equal(t, "0.0000", charges[2].TaxRate, "a real 0% rate is accepted")
	assert.Zero(t, charges[2].Tax)
}

func TestWithTaxRates_Refuses(t *testing.T) {
	rated := `[{"id":"i","itemPrice":[{"priceType":"recurring","unitPrice":1,"taxRate":0.2}]}]`
	for name, tc := range map[string]struct {
		items string
		rates map[string]json.Number
		msg   string
	}{
		"not a list":              {`{"a":1}`, map[string]json.Number{"i": "0.2"}, "not a list"},
		"no rates":                {rated, nil, "names no item"},
		"unknown key":             {rated, map[string]json.Number{"x": "0.2"}, `no item "x"`},
		"rate already there":      {rated, map[string]json.Number{"i": "0.3"}, "has a taxRate already"},
		"rate above 1":            {unratedOrder, map[string]json.Number{"i-1": "1.5"}, "invalid taxRate"},
		"negative rate":           {unratedOrder, map[string]json.Number{"i-1": "-0.1"}, "invalid taxRate"},
		"item without recurring":  {`[{"id":"i","itemPrice":[{"priceType":"oneTime"}]}]`, map[string]json.Number{"i": "0.2"}, "no recurring price"},
		"item without any prices": {`[{"id":"i"}]`, map[string]json.Number{"i": "0.2"}, "no recurring price"},
		"no items":                {``, map[string]json.Number{"i": "0.2"}, `no item "i"`},
	} {
		_, err := domain.WithTaxRates(json.RawMessage(tc.items), tc.rates)
		require.ErrorIs(t, err, domain.ErrInvalidRating, name)
		assert.ErrorContains(t, err, tc.msg, name)
	}
}

func TestOrderCancelled(t *testing.T) {
	ok := domain.OrderCancelled{OrderID: uuid.NewString(), Result: domain.CancelResultCancelled}
	assert.NoError(t, ok.Validate())
	assert.ErrorIs(t, domain.OrderCancelled{OrderID: "x"}.Validate(), domain.ErrInvalidEvent)

	for result, want := range map[string]bool{"cancelled": true, "already_cancelled": true, "not_found": false, "": false} {
		assert.Equal(t, want, domain.OrderCancelled{Result: result}.Reverses(), result)
	}
}
