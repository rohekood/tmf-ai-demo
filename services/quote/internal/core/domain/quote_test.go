package domain_test

import (
	"errors"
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
}

func TestErrorsAreDistinct(t *testing.T) {
	assert.False(t, errors.Is(domain.ErrNotFound, domain.ErrQuoteExpired))
}
