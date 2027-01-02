package domain_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/quote/internal/core/domain"
)

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func TestParsePricedCart_ReadsTheCartAsPricingPricedIt(t *testing.T) {
	c, err := domain.ParsePricedCart([]byte(`{"id":"cart-1","customerId":"u1","status":"Active","version":4,
		"items":[{"id":"i1","offeringId":"off","quantity":2,"unitAmount":15.99,"currency":"EUR","productConfig":{}}],
		"totalPriceAmount":39.66,"totalNetAmount":31.98,"totalTaxAmount":7.68,"taxRate":0.24,"totalPriceCurrency":"EUR"}`))

	require.NoError(t, err)
	assert.Equal(t, domain.PricedCart{
		CartID: "cart-1", CustomerID: "u1", Version: 4,
		Items:  []domain.Item{{ID: "i1", OfferingID: "off", Quantity: 2, UnitAmount: 15.99, Currency: "EUR"}},
		Totals: domain.Totals{Net: 31.98, Tax: 7.68, Gross: 39.66, TaxRate: 0.24, Currency: "EUR"},
	}, c)
}

// The cart used to publish its CHAR(3) currency blank-padded for unpriced carts, and such events
// may already be in the broker.
func TestParsePricedCart_TrimsBlankPaddedCurrencies(t *testing.T) {
	c, err := domain.ParsePricedCart([]byte(`{"id":"c","items":[{"id":"i","currency":" EUR "},{"id":"j","currency":"   "}],"totalPriceCurrency":"   "}`))

	require.NoError(t, err)
	assert.Equal(t, "", c.Totals.Currency)
	assert.Equal(t, "EUR", c.Items[0].Currency)
	assert.Equal(t, "", c.Items[1].Currency)
}

func TestParsePricedCart_RejectsWhatCanNeverBeProcessed(t *testing.T) {
	for name, payload := range map[string]string{"not JSON": "{", "no id": `{"customerId":"u1"}`} {
		t.Run(name, func(t *testing.T) {
			_, err := domain.ParsePricedCart([]byte(payload))
			assert.ErrorIs(t, err, domain.ErrInvalidEvent)
		})
	}
}

func TestNewQuote_SnapshotsTheCartWithAValidityWindow(t *testing.T) {
	cart := domain.PricedCart{
		CartID: "c", CustomerID: "u", Version: 3, Items: []domain.Item{{ID: "i"}},
		Totals: domain.Totals{Gross: 12, Currency: "EUR"},
	}

	q, err := domain.NewQuote("q1", cart, t0.In(time.FixedZone("x", 7200)), 48*time.Hour)

	require.NoError(t, err)
	assert.Equal(t, domain.StateApproved, q.State)
	assert.Equal(t, "c", q.CartID)
	assert.Equal(t, 3, q.CartVersion)
	assert.Equal(t, cart.Items, q.Items)
	assert.Equal(t, cart.Totals, q.Totals)
	assert.Equal(t, t0, q.CreatedAt)
	assert.Equal(t, t0.Add(48*time.Hour), q.ValidUntil)
	assert.Nil(t, q.AcceptedAt)
}

func TestNewQuote_RefusesAnEmptyCart(t *testing.T) {
	_, err := domain.NewQuote("q1", domain.PricedCart{CartID: "c"}, t0, time.Hour)
	assert.ErrorIs(t, err, domain.ErrCartNotPriced)
}

func TestEffectiveState(t *testing.T) {
	q := domain.Quote{State: domain.StateApproved, ValidUntil: t0}
	assert.Equal(t, domain.StateApproved, q.EffectiveState(t0.Add(-time.Second)))
	assert.Equal(t, domain.StateCancelled, q.EffectiveState(t0), "the end of the window is already expired")
	assert.Equal(t, domain.StateCancelled, q.EffectiveState(t0.Add(time.Hour)))

	q.State = domain.StateAccepted
	assert.Equal(t, domain.StateAccepted, q.EffectiveState(t0.Add(time.Hour)), "an accepted quote stays accepted")

	q.State = domain.StateRejected
	assert.Equal(t, domain.StateRejected, q.EffectiveState(t0.Add(time.Hour)), "a rejected quote stays rejected, not cancelled")

	q.State = domain.StateCancelled
	assert.Equal(t, domain.StateCancelled, q.EffectiveState(t0.Add(-time.Hour)), "a cancelled quote is cancelled within its validity")
}

func TestErrorsAreDistinct(t *testing.T) {
	assert.False(t, errors.Is(domain.ErrNotFound, domain.ErrQuoteExpired))
}

func TestParseCartUpdated_ReadsTheCartIDAndVersion(t *testing.T) {
	id, version, err := domain.ParseCartUpdated([]byte(`{"id":"cart-1","version":5,"items":[]}`))
	require.NoError(t, err)
	assert.Equal(t, "cart-1", id)
	assert.Equal(t, 5, version)

	for name, payload := range map[string]string{"not JSON": "{", "no id": `{"version":2}`} {
		t.Run(name, func(t *testing.T) {
			_, _, err := domain.ParseCartUpdated([]byte(payload))
			assert.ErrorIs(t, err, domain.ErrInvalidEvent)
		})
	}
}

func TestAcceptedEvent_CarriesTheQuoteSnapshotAsAPendingOutboxEvent(t *testing.T) {
	at := t0.Add(time.Minute)
	q := domain.Quote{
		ID: "q1", CartID: "c", CartVersion: 3, CustomerID: "u", AcceptedAt: &at, ValidUntil: t0.Add(time.Hour),
		Items:  []domain.Item{{ID: "i", OfferingID: "off", Quantity: 2, UnitAmount: 5, Currency: "EUR"}},
		Totals: domain.Totals{Net: 10, Tax: 2.4, Gross: 12.4, TaxRate: 0.24, Currency: "EUR"},
	}

	e := domain.AcceptedEvent("evt-1", q, t0)

	assert.Equal(t, "evt-1", e.ID)
	assert.Equal(t, "evt.quote.accepted", e.Topic)
	assert.Equal(t, domain.OutboxStatusPending, e.Status)
	assert.Equal(t, t0, e.CreatedAt)
	assert.JSONEq(t, `{"quoteId":"q1","cartId":"c","cartVersion":3,"customerId":"u",
		"acceptedAt":"2026-12-01T10:01:00Z","validUntil":"2026-12-01T11:00:00Z",
		"items":[{"id":"i","offeringId":"off","quantity":2,"unitAmount":5,"currency":"EUR"}],
		"totals":{"net":10,"tax":2.4,"gross":12.4,"taxRate":0.24,"currency":"EUR"}}`, string(e.Payload))

	empty := domain.AcceptedEvent("e", domain.Quote{}, t0)
	assert.Contains(t, string(empty.Payload), `"items":[]`, "no items is an empty array, not null")
}

const feeCart = `{"id":"cart-1","customerId":"u1","version":2,
	"items":[{"id":"i1","offeringId":"off","quantity":2,"unitAmount":29.9,"currency":"EUR",
		"itemPrice":[{"priceType":"recurring","unitPrice":29.9,"currency":"EUR","taxRate":0.24},
			{"priceType":"oneTime","unitPrice":99,"currency":"EUR","taxRate":0.24,"netAmount":198,"taxAmount":47.52}]},
		{"id":"i2","offeringId":"other","quantity":1,"unitAmount":5,"currency":"EUR"}],
	"totalPriceAmount":88.0,"totalNetAmount":70.97,"totalTaxAmount":17.03,"taxRate":0.24,"totalPriceCurrency":"EUR",
	"cartTotalPrice":[{"priceType":"recurring","amount":88.0,"netAmount":70.97,"taxAmount":17.03,"taxRate":0.24,"currency":"EUR"},
		{"priceType":"oneTime","amount":245.52,"netAmount":198,"taxAmount":47.52,"taxRate":0.24,"currency":"EUR"}]}`

func TestParsePricedCart_ReadsTheOneTimeFeeNextToTheRecurringPrice(t *testing.T) {
	c, err := domain.ParsePricedCart([]byte(feeCart))

	require.NoError(t, err)
	assert.Equal(t, &domain.OneTimeFee{UnitAmount: 99, TaxRate: 0.24, Net: 198, Tax: 47.52}, c.Items[0].OneTime)
	assert.Nil(t, c.Items[1].OneTime, "an item without a fee has no oneTime price")
	assert.InDelta(t, 29.9, c.Items[0].UnitAmount, 0.001, "the recurring price is unchanged")
	assert.Equal(t, &domain.OneTimeTotal{Net: 198, Tax: 47.52, Gross: 245.52, TaxRate: 0.24}, c.Totals.OneTime)
	assert.InDelta(t, 88.0, c.Totals.Gross, 0.001, "the recurring total never includes the fee")
}

func TestParsePricedCart_WithoutAFeeThereIsNoOneTimePrice(t *testing.T) {
	c, err := domain.ParsePricedCart([]byte(`{"id":"c","items":[{"id":"i","itemPrice":[{"priceType":"recurring","unitPrice":1}]}],
		"cartTotalPrice":[{"priceType":"recurring","amount":1}]}`))

	require.NoError(t, err)
	assert.Nil(t, c.Totals.OneTime)
	assert.Nil(t, c.Items[0].OneTime)
}

func TestParsePricedCart_ItemPriceAbsentNullOrEmptyIsNoFee(t *testing.T) {
	for name, item := range map[string]string{
		"absent (an old snapshot)": `{"id":"i"}`,
		"null":                     `{"id":"i","itemPrice":null}`,
		"empty":                    `{"id":"i","itemPrice":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			c, err := domain.ParsePricedCart([]byte(`{"id":"c","items":[` + item + `]}`))

			require.NoError(t, err)
			assert.Nil(t, c.Items[0].OneTime)
		})
	}
}

func TestAcceptedEvent_CarriesTheOneTimeFeeAdditively(t *testing.T) {
	q := domain.Quote{
		ID: "q1", Items: []domain.Item{{ID: "i", Quantity: 2, UnitAmount: 5, Currency: "EUR",
			OneTime: &domain.OneTimeFee{UnitAmount: 99, TaxRate: 0.24, Net: 198, Tax: 47.52}}},
		Totals: domain.Totals{Net: 10, Currency: "EUR", OneTime: &domain.OneTimeTotal{Net: 198, Tax: 47.52, Gross: 245.52, TaxRate: 0.24}},
	}

	e := domain.AcceptedEvent("e", q, t0)

	assert.Contains(t, string(e.Payload), `"oneTime":{"unitAmount":99,"taxRate":0.24,"netAmount":198,"taxAmount":47.52}`)
	assert.Contains(t, string(e.Payload), `"oneTime":{"net":198,"tax":47.52,"gross":245.52,"taxRate":0.24}`)
}

// The per-item VAT rate of the recurring entry is read as Pricing answered it: a real 0% stays 0,
// an entry without taxRate (priced before the cart published it) is unknown (nil), never 0.
func TestParsePricedCart_ReadsTheRecurringTaxRatePerItem(t *testing.T) {
	c, err := domain.ParsePricedCart([]byte(feeCart))
	require.NoError(t, err)
	require.NotNil(t, c.Items[0].TaxRate)
	assert.InDelta(t, 0.24, *c.Items[0].TaxRate, 1e-9)
	assert.Nil(t, c.Items[1].TaxRate, "an item without itemPrice has an unknown rate")

	c, err = domain.ParsePricedCart([]byte(`{"id":"c","items":[
		{"id":"zero","itemPrice":[{"priceType":"recurring","unitPrice":1,"taxRate":0}]},
		{"id":"unknown","itemPrice":[{"priceType":"recurring","unitPrice":1}]},
		{"id":"fee","itemPrice":[{"priceType":"recurring","unitPrice":1,"taxRate":0.1},{"priceType":"oneTime","unitPrice":5}]}]}`))
	require.NoError(t, err)
	require.NotNil(t, c.Items[0].TaxRate)
	assert.Zero(t, *c.Items[0].TaxRate, "a real 0% rate is kept")
	assert.Nil(t, c.Items[1].TaxRate, "no taxRate is unknown, not 0")
	assert.InDelta(t, 0.1, *c.Items[2].TaxRate, 1e-9)
	assert.Zero(t, c.Items[2].OneTime.TaxRate, "a oneTime entry without taxRate reads as before: 0")
}

func TestAcceptedEvent_CarriesTheRecurringTaxRateAdditively(t *testing.T) {
	rate, zero := 0.24, 0.0
	q := domain.Quote{ID: "q1", Items: []domain.Item{
		{ID: "a", UnitAmount: 5, TaxRate: &rate}, {ID: "z", UnitAmount: 5, TaxRate: &zero}, {ID: "u", UnitAmount: 5}}}

	e := domain.AcceptedEvent("e", q, t0)

	assert.Contains(t, string(e.Payload), `{"id":"a","offeringId":"","quantity":0,"unitAmount":5,"currency":"","taxRate":0.24}`)
	assert.Contains(t, string(e.Payload), `"taxRate":0}`, "a real 0% rate is emitted")
	assert.Contains(t, string(e.Payload), `{"id":"u","offeringId":"","quantity":0,"unitAmount":5,"currency":""}`,
		"an unknown rate is omitted, never 0")
}

const discountedCart = `{"id":"cart-1","version":2,"items":[
	{"id":"i1","offeringId":"off","quantity":2,"unitAmount":35,"currency":"EUR",
		"itemPrice":[{"priceType":"recurring","unitPrice":35,"currency":"EUR","taxRate":0.24,"priceAlteration":[
			{"name":"VIP tier discount","priceType":"recurring","price":{"dutyFreeAmount":{"unit":"EUR","value":-4}}},
			{"name":"Summer","priceType":"recurring","price":{"dutyFreeAmount":{"unit":"EUR","value":-1.01}}}]}]},
	{"id":"i2","offeringId":"other","quantity":1,"unitAmount":5,"currency":"EUR",
		"itemPrice":[{"priceType":"recurring","unitPrice":5,"currency":"EUR"}]}]}`

// The cart's priceAlteration of the recurring entry is read as published (amounts untouched, so the
// rounding is Pricing's), an undiscounted item has none, and the event carries them additively.
func TestParsePricedCart_ReadsPriceAlterationOfTheRecurringEntry(t *testing.T) {
	c, err := domain.ParsePricedCart([]byte(discountedCart))

	require.NoError(t, err)
	assert.Equal(t, []domain.PriceAlteration{
		{Name: "VIP tier discount", PriceType: "recurring", Price: domain.AlterationPrice{DutyFreeAmount: domain.Money{Unit: "EUR", Value: -4}}},
		{Name: "Summer", PriceType: "recurring", Price: domain.AlterationPrice{DutyFreeAmount: domain.Money{Unit: "EUR", Value: -1.01}}},
	}, c.Items[0].PriceAlterations)
	assert.Nil(t, c.Items[1].PriceAlterations)

	e := domain.AcceptedEvent("e", domain.Quote{Items: c.Items}, t0)
	assert.Contains(t, string(e.Payload), `"priceAlteration":[{"name":"VIP tier discount","priceType":"recurring","price":{"dutyFreeAmount":{"unit":"EUR","value":-4}}}`)
	assert.Equal(t, 1, strings.Count(string(e.Payload), "priceAlteration"), "an undiscounted item has no key")
}
