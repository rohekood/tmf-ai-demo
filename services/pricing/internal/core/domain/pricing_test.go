package domain_test

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/pricing/internal/core/domain"
)

func TestTierDiscount(t *testing.T) {
	assert.InDelta(t, 0.20, domain.TierDiscount(domain.TierVIP), 1e-9)
	assert.InDelta(t, 0.10, domain.TierDiscount(domain.TierPremium), 1e-9)
	assert.Zero(t, domain.TierDiscount(domain.TierStandard))
	assert.Zero(t, domain.TierDiscount("Gold"))
}

var now = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

var prices = map[string]domain.ListPrice{
	"o1": {OfferingID: "o1", Amount: 50, Currency: "EUR"},
	"o2": {OfferingID: "o2", Amount: 19.99, Currency: "EUR"},
	"o3": {OfferingID: "o3", Amount: 10, Currency: "USD"},
}

func session(items ...domain.CartItem) domain.CartSession {
	return domain.CartSession{CartID: "c1", CustomerID: "u1", Version: 4, Items: items}
}

func TestCalculate_StandardHasNoDiscount(t *testing.T) {
	got, err := domain.Calculate(session(
		domain.CartItem{ID: "i1", OfferingID: "o1", Quantity: 2},
		domain.CartItem{ID: "i2", OfferingID: "o2", Quantity: 1},
	), prices, domain.TierStandard, nil, now, 0)
	require.NoError(t, err)
	assert.Equal(t, "c1", got.CartID)
	assert.Equal(t, 4, got.ForVersion)
	assert.Equal(t, "EUR", got.Currency)
	assert.InDelta(t, 119.99, got.TotalAmount, 1e-9)
	require.Len(t, got.Items, 2)
	assert.Equal(t, domain.ItemPrice{ItemID: "i1", UnitPrice: 50, Currency: "EUR"}, got.Items[0])
}

func TestCalculate_TierDiscountIsListedAndRounded(t *testing.T) {
	got, err := domain.Calculate(session(domain.CartItem{ID: "i1", OfferingID: "o2", Quantity: 3}), prices, domain.TierVIP, nil, now, 0)
	require.NoError(t, err)
	require.Len(t, got.Items, 1)
	// 19.99 * 20% = 3.998 -> 4.00 off; 15.99 each, 47.97 in total.
	assert.InDelta(t, 15.99, got.Items[0].UnitPrice, 1e-9)
	assert.Equal(t, []domain.Discount{{Name: "VIP tier discount", Amount: -4}}, got.Items[0].Discounts)
	assert.InDelta(t, 47.97, got.TotalAmount, 1e-9)
}

func TestCalculate_SkipsItemsWithoutQuantity(t *testing.T) {
	got, err := domain.Calculate(session(
		domain.CartItem{ID: "i1", OfferingID: "o1", Quantity: 0},
		domain.CartItem{ID: "i2", OfferingID: "unknown", Quantity: -1},
		domain.CartItem{ID: "i3", OfferingID: "o1", Quantity: 1},
	), prices, domain.TierPremium, nil, now, 0)
	require.NoError(t, err)
	require.Len(t, got.Items, 1)
	assert.Equal(t, "i3", got.Items[0].ItemID)
	assert.InDelta(t, 45, got.TotalAmount, 1e-9)
}

func TestCalculate_Failures(t *testing.T) {
	_, err := domain.Calculate(session(), prices, domain.TierVIP, nil, now, 0)
	assert.ErrorIs(t, err, domain.ErrNothingToPrice)

	_, err = domain.Calculate(session(domain.CartItem{ID: "i1", OfferingID: "o1", Quantity: 0}), prices, domain.TierVIP, nil, now, 0)
	assert.ErrorIs(t, err, domain.ErrNothingToPrice)

	_, err = domain.Calculate(session(domain.CartItem{ID: "i1", OfferingID: "nope", Quantity: 1}), prices, domain.TierVIP, nil, now, 0)
	assert.ErrorIs(t, err, domain.ErrNoPrice)
	assert.ErrorContains(t, err, "nope")

	_, err = domain.Calculate(session(
		domain.CartItem{ID: "i1", OfferingID: "o1", Quantity: 1},
		domain.CartItem{ID: "i2", OfferingID: "o3", Quantity: 1},
	), prices, domain.TierVIP, nil, now, 0)
	assert.ErrorIs(t, err, domain.ErrMixedCurrency)
}

func TestCalculate_NoTaxWhenTheRateIsZero(t *testing.T) {
	got, err := domain.Calculate(session(domain.CartItem{ID: "i1", OfferingID: "o1", Quantity: 2}), prices, domain.TierStandard, nil, now, 0)
	require.NoError(t, err)
	assert.InDelta(t, 100, got.NetAmount, 1e-9)
	assert.Zero(t, got.TaxAmount)
	assert.Zero(t, got.TaxRate)
	assert.InDelta(t, 100, got.TotalAmount, 1e-9)
}

// Tax is exclusive: the list prices are net, the tax is added once on the net total, and the
// total is the gross amount the customer pays.
func TestCalculate_AddsTaxOnTheNetTotal(t *testing.T) {
	got, err := domain.Calculate(session(
		domain.CartItem{ID: "i1", OfferingID: "o1", Quantity: 2},
		domain.CartItem{ID: "i2", OfferingID: "o2", Quantity: 1},
	), prices, domain.TierStandard, nil, now, 0.20)
	require.NoError(t, err)
	// net 119.99; tax 20% = 23.998 -> 24.00; gross 143.99.
	assert.InDelta(t, 119.99, got.NetAmount, 1e-9)
	assert.InDelta(t, 24.00, got.TaxAmount, 1e-9)
	assert.InDelta(t, 0.20, got.TaxRate, 1e-9)
	assert.InDelta(t, 143.99, got.TotalAmount, 1e-9)
	assert.InDelta(t, 50, got.Items[0].UnitPrice, 1e-9, "item unit prices stay net")
}

func TestCalculate_TaxIsOnThePriceAfterTheTierDiscount(t *testing.T) {
	got, err := domain.Calculate(session(domain.CartItem{ID: "i1", OfferingID: "o2", Quantity: 3}), prices, domain.TierVIP, nil, now, 0.19)
	require.NoError(t, err)
	// net 47.97; tax 19% = 9.1143 -> 9.11; gross 57.08.
	assert.InDelta(t, 47.97, got.NetAmount, 1e-9)
	assert.InDelta(t, 9.11, got.TaxAmount, 1e-9)
	assert.InDelta(t, 57.08, got.TotalAmount, 1e-9)
}

func TestParseVATRate(t *testing.T) {
	for in, want := range map[string]float64{"": 0, "0": 0, "0.2": 0.2, " 0.19 ": 0.19, "1": 1} {
		got, err := domain.ParseVATRate(in)
		require.NoError(t, err, in)
		assert.InDelta(t, want, got, 1e-9, in)
	}
	for _, bad := range []string{"abc", "-0.1", "1.01", "NaN", "Inf", "20%"} {
		_, err := domain.ParseVATRate(bad)
		assert.Error(t, err, bad)
	}
}

// Money rounds half up to the cent. Several of these taxes are exactly half a cent in decimal
// but a hair below it in binary floating point (0.35 x 10% is 3.4999999999999996 cents), which a
// plain math.Round(v*100) rounds down.
func TestCalculate_TaxRoundsHalfCentsUp(t *testing.T) {
	for _, tc := range []struct {
		net, rate, tax, total float64
	}{
		{0.05, 0.25, 0.01, 0.06},     // 0.0125 is below half a cent: down
		{0.06, 0.25, 0.02, 0.08},     // 0.015 exactly: up
		{0.30, 0.25, 0.08, 0.38},     // 0.075 exactly: up
		{0.35, 0.10, 0.04, 0.39},     // 0.035 exactly, binary 3.4999999999999996 cents: up
		{0.70, 0.05, 0.04, 0.74},     // 0.035 exactly, binary below: up
		{0.58, 0.25, 0.15, 0.73},     // 0.145 exactly, binary below: up
		{1.14, 0.25, 0.29, 1.43},     // 0.285 exactly, binary below: up
		{2.01, 0.50, 1.01, 3.02},     // 1.005 exactly, binary below: up
		{10.00, 0.0124, 0.12, 10.12}, // 0.124 is below half: down
	} {
		prices := map[string]domain.ListPrice{"o": {OfferingID: "o", Amount: tc.net, Currency: "EUR"}}
		got, err := domain.Calculate(session(domain.CartItem{ID: "i", OfferingID: "o", Quantity: 1}), prices, domain.TierStandard, nil, now, tc.rate)
		require.NoError(t, err)
		assert.Equal(t, tc.tax, got.TaxAmount, "tax on %v at %v", tc.net, tc.rate)
		assert.Equal(t, tc.total, got.TotalAmount, "total for %v at %v", tc.net, tc.rate)
	}
}

func oneItem() domain.CartSession {
	return session(domain.CartItem{ID: "i1", OfferingID: "o1", Quantity: 2})
}

func TestCalculate_ActiveCampaignIsANamedDiscountAndLowersTheTotal(t *testing.T) {
	campaigns := []domain.Campaign{{ID: "k1", Name: "Winter sale", Percent: 15}}
	got, err := domain.Calculate(oneItem(), prices, domain.TierStandard, campaigns, now, 0)
	require.NoError(t, err)
	require.Len(t, got.Items, 1)
	assert.Equal(t, []domain.Discount{{Name: "Winter sale", Amount: -7.5}}, got.Items[0].Discounts)
	assert.InDelta(t, 42.5, got.Items[0].UnitPrice, 1e-9)
	assert.InDelta(t, 85, got.TotalAmount, 1e-9, "100 without the campaign")
}

// The tier discount and the campaigns are each a percentage of the list price and add up.
func TestCalculate_CampaignsStackWithTheTierDiscountOnTheListPrice(t *testing.T) {
	campaigns := []domain.Campaign{{ID: "k1", Name: "Winter sale", Percent: 10}, {ID: "k2", Name: "Loyalty", Percent: 5}}
	got, err := domain.Calculate(oneItem(), prices, domain.TierVIP, campaigns, now, 0.25)
	require.NoError(t, err)
	assert.Equal(t, []domain.Discount{{Name: "VIP tier discount", Amount: -10}, {Name: "Winter sale", Amount: -5}, {Name: "Loyalty", Amount: -2.5}}, got.Items[0].Discounts)
	assert.InDelta(t, 32.5, got.Items[0].UnitPrice, 1e-9)
	assert.InDelta(t, 65, got.NetAmount, 1e-9)
	assert.InDelta(t, 81.25, got.TotalAmount, 1e-9, "VAT is added on the discounted net")
}

func TestCalculate_CampaignsThatDoNotApplyAreIgnored(t *testing.T) {
	campaigns := []domain.Campaign{
		{ID: "expired", Name: "Autumn sale", Percent: 50, ValidTo: now.Add(-time.Hour)},
		{ID: "future", Name: "Spring sale", Percent: 50, ValidFrom: now.Add(time.Hour)},
		{ID: "other", Name: "Router offer", Percent: 50, OfferingIDs: []string{"o2"}},
	}
	got, err := domain.Calculate(oneItem(), prices, domain.TierStandard, campaigns, now, 0)
	require.NoError(t, err)
	assert.Empty(t, got.Items[0].Discounts)
	assert.InDelta(t, 100, got.TotalAmount, 1e-9)
}

func TestCalculate_CampaignOnlyDiscountsTheOfferingsItCovers(t *testing.T) {
	campaigns := []domain.Campaign{{ID: "k1", Name: "Router offer", Percent: 50, OfferingIDs: []string{"o2"}}}
	got, err := domain.Calculate(session(
		domain.CartItem{ID: "i1", OfferingID: "o1", Quantity: 1},
		domain.CartItem{ID: "i2", OfferingID: "o2", Quantity: 1},
	), prices, domain.TierStandard, campaigns, now, 0)
	require.NoError(t, err)
	assert.Empty(t, got.Items[0].Discounts)
	assert.Equal(t, []domain.Discount{{Name: "Router offer", Amount: -10}}, got.Items[1].Discounts)
	assert.InDelta(t, 59.99, got.TotalAmount, 1e-9)
}

// Discounts never take the unit price below zero: the last one is cut to what is left.
func TestCalculate_DiscountsNeverGoBelowZero(t *testing.T) {
	campaigns := []domain.Campaign{{ID: "k1", Name: "Half", Percent: 50}, {ID: "k2", Name: "Most", Percent: 100}}
	got, err := domain.Calculate(oneItem(), prices, domain.TierVIP, campaigns, now, 0)
	require.NoError(t, err)
	assert.Equal(t, []domain.Discount{{Name: "VIP tier discount", Amount: -10}, {Name: "Half", Amount: -25}, {Name: "Most", Amount: -15}}, got.Items[0].Discounts)
	assert.Zero(t, got.Items[0].UnitPrice)
	assert.Zero(t, got.TotalAmount)

	more := append(campaigns, domain.Campaign{ID: "k3", Name: "Extra", Percent: 10})
	got, err = domain.Calculate(oneItem(), prices, domain.TierVIP, more, now, 0)
	require.NoError(t, err)
	assert.Len(t, got.Items[0].Discounts, 3, "nothing is left for a discount that would be 0")
}

func TestCampaign_AppliesToTheWindowHalfOpen(t *testing.T) {
	c := domain.Campaign{ValidFrom: now, ValidTo: now.Add(time.Hour)}
	assert.True(t, c.AppliesTo("o1", now), "valid from is inclusive")
	assert.False(t, c.AppliesTo("o1", now.Add(-time.Nanosecond)))
	assert.False(t, c.AppliesTo("o1", now.Add(time.Hour)), "valid to is exclusive")
	assert.True(t, domain.Campaign{}.AppliesTo("o1", now), "no bounds, no offerings: always, everything")
}

func TestCampaign_Validate(t *testing.T) {
	ok := domain.Campaign{ID: validID, Name: "Sale", Percent: 10}
	require.NoError(t, ok.Validate())
	ok.Percent = 100
	require.NoError(t, ok.Validate())
	for name, mutate := range map[string]func(*domain.Campaign){
		"no id":          func(c *domain.Campaign) { c.ID = "" },
		"not a uuid":     func(c *domain.Campaign) { c.ID = "k1" },
		"no name":        func(c *domain.Campaign) { c.Name = " " },
		"zero percent":   func(c *domain.Campaign) { c.Percent = 0 },
		"over 100":       func(c *domain.Campaign) { c.Percent = 100.01 },
		"NaN":            func(c *domain.Campaign) { c.Percent = math.NaN() },
		"ends too early": func(c *domain.Campaign) { c.ValidFrom, c.ValidTo = now, now },
	} {
		t.Run(name, func(t *testing.T) {
			c := domain.Campaign{ID: validID, Name: "Sale", Percent: 10}
			mutate(&c)
			assert.ErrorIs(t, c.Validate(), domain.ErrInvalidCampaign)
		})
	}
}

const validID = "00000000-0000-4000-8000-0000000000c1"

func TestValidateID(t *testing.T) {
	require.NoError(t, domain.ValidateID("x", validID))
	for _, id := range []string{"", "k1", "{" + validID + "}", "urn:uuid:" + validID, strings.ReplaceAll(validID, "-", "")} {
		err := domain.ValidateID("x", id)
		assert.ErrorIs(t, err, domain.ErrInvalidID, id)
	}
}
