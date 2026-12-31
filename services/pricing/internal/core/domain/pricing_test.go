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
	), prices, domain.TierStandard, nil, now, domain.FlatTax(0))
	require.NoError(t, err)
	assert.Equal(t, "c1", got.CartID)
	assert.Equal(t, 4, got.ForVersion)
	assert.Equal(t, "EUR", got.Currency)
	assert.InDelta(t, 119.99, got.TotalAmount, 1e-9)
	require.Len(t, got.Items, 2)
	assert.Equal(t, domain.ItemPrice{ItemID: "i1", UnitPrice: 50, Currency: "EUR"}, got.Items[0])
}

func TestCalculate_TierDiscountIsListedAndRounded(t *testing.T) {
	got, err := domain.Calculate(session(domain.CartItem{ID: "i1", OfferingID: "o2", Quantity: 3}), prices, domain.TierVIP, nil, now, domain.FlatTax(0))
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
	), prices, domain.TierPremium, nil, now, domain.FlatTax(0))
	require.NoError(t, err)
	require.Len(t, got.Items, 1)
	assert.Equal(t, "i3", got.Items[0].ItemID)
	assert.InDelta(t, 45, got.TotalAmount, 1e-9)
}

func TestCalculate_Failures(t *testing.T) {
	_, err := domain.Calculate(session(), prices, domain.TierVIP, nil, now, domain.FlatTax(0))
	assert.ErrorIs(t, err, domain.ErrNothingToPrice)

	_, err = domain.Calculate(session(domain.CartItem{ID: "i1", OfferingID: "o1", Quantity: 0}), prices, domain.TierVIP, nil, now, domain.FlatTax(0))
	assert.ErrorIs(t, err, domain.ErrNothingToPrice)

	_, err = domain.Calculate(session(domain.CartItem{ID: "i1", OfferingID: "nope", Quantity: 1}), prices, domain.TierVIP, nil, now, domain.FlatTax(0))
	assert.ErrorIs(t, err, domain.ErrNoPrice)
	assert.ErrorContains(t, err, "nope")

	_, err = domain.Calculate(session(
		domain.CartItem{ID: "i1", OfferingID: "o1", Quantity: 1},
		domain.CartItem{ID: "i2", OfferingID: "o3", Quantity: 1},
	), prices, domain.TierVIP, nil, now, domain.FlatTax(0))
	assert.ErrorIs(t, err, domain.ErrMixedCurrency)
}

func TestCalculate_NoTaxWhenTheRateIsZero(t *testing.T) {
	got, err := domain.Calculate(session(domain.CartItem{ID: "i1", OfferingID: "o1", Quantity: 2}), prices, domain.TierStandard, nil, now, domain.FlatTax(0))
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
	), prices, domain.TierStandard, nil, now, domain.FlatTax(0.20))
	require.NoError(t, err)
	// net 119.99; tax 20% = 23.998 -> 24.00; gross 143.99.
	assert.InDelta(t, 119.99, got.NetAmount, 1e-9)
	assert.InDelta(t, 24.00, got.TaxAmount, 1e-9)
	assert.InDelta(t, 0.20, got.TaxRate, 1e-9)
	assert.InDelta(t, 143.99, got.TotalAmount, 1e-9)
	assert.InDelta(t, 50, got.Items[0].UnitPrice, 1e-9, "item unit prices stay net")
}

func TestCalculate_TaxIsOnThePriceAfterTheTierDiscount(t *testing.T) {
	got, err := domain.Calculate(session(domain.CartItem{ID: "i1", OfferingID: "o2", Quantity: 3}), prices, domain.TierVIP, nil, now, domain.FlatTax(0.19))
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
		got, err := domain.Calculate(session(domain.CartItem{ID: "i", OfferingID: "o", Quantity: 1}), prices, domain.TierStandard, nil, now, domain.FlatTax(tc.rate))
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
	got, err := domain.Calculate(oneItem(), prices, domain.TierStandard, campaigns, now, domain.FlatTax(0))
	require.NoError(t, err)
	require.Len(t, got.Items, 1)
	assert.Equal(t, []domain.Discount{{Name: "Winter sale", Amount: -7.5}}, got.Items[0].Discounts)
	assert.InDelta(t, 42.5, got.Items[0].UnitPrice, 1e-9)
	assert.InDelta(t, 85, got.TotalAmount, 1e-9, "100 without the campaign")
}

// The tier discount and the campaigns are each a percentage of the list price and add up.
func TestCalculate_CampaignsStackWithTheTierDiscountOnTheListPrice(t *testing.T) {
	campaigns := []domain.Campaign{{ID: "k1", Name: "Winter sale", Percent: 10}, {ID: "k2", Name: "Loyalty", Percent: 5}}
	got, err := domain.Calculate(oneItem(), prices, domain.TierVIP, campaigns, now, domain.FlatTax(0.25))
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
	got, err := domain.Calculate(oneItem(), prices, domain.TierStandard, campaigns, now, domain.FlatTax(0))
	require.NoError(t, err)
	assert.Empty(t, got.Items[0].Discounts)
	assert.InDelta(t, 100, got.TotalAmount, 1e-9)
}

func TestCalculate_CampaignOnlyDiscountsTheOfferingsItCovers(t *testing.T) {
	campaigns := []domain.Campaign{{ID: "k1", Name: "Router offer", Percent: 50, OfferingIDs: []string{"o2"}}}
	got, err := domain.Calculate(session(
		domain.CartItem{ID: "i1", OfferingID: "o1", Quantity: 1},
		domain.CartItem{ID: "i2", OfferingID: "o2", Quantity: 1},
	), prices, domain.TierStandard, campaigns, now, domain.FlatTax(0))
	require.NoError(t, err)
	assert.Empty(t, got.Items[0].Discounts)
	assert.Equal(t, []domain.Discount{{Name: "Router offer", Amount: -10}}, got.Items[1].Discounts)
	assert.InDelta(t, 59.99, got.TotalAmount, 1e-9)
}

// Discounts never take the unit price below zero: the last one is cut to what is left.
func TestCalculate_DiscountsNeverGoBelowZero(t *testing.T) {
	campaigns := []domain.Campaign{{ID: "k1", Name: "Half", Percent: 50}, {ID: "k2", Name: "Most", Percent: 100}}
	got, err := domain.Calculate(oneItem(), prices, domain.TierVIP, campaigns, now, domain.FlatTax(0))
	require.NoError(t, err)
	assert.Equal(t, []domain.Discount{{Name: "VIP tier discount", Amount: -10}, {Name: "Half", Amount: -25}, {Name: "Most", Amount: -15}}, got.Items[0].Discounts)
	assert.Zero(t, got.Items[0].UnitPrice)
	assert.Zero(t, got.TotalAmount)

	more := append(campaigns, domain.Campaign{ID: "k3", Name: "Extra", Percent: 10})
	got, err = domain.Calculate(oneItem(), prices, domain.TierVIP, more, now, domain.FlatTax(0))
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

func TestTaxTable_RateResolution(t *testing.T) {
	tax := domain.TaxTable{Default: 0.24, Rates: map[string]float64{"reduced": 0.10, "reduced@FI": 0.14, "books": 0}}
	for _, tc := range []struct {
		category, region string
		want             float64
	}{
		{"", "", 0.24},          // no category: the default
		{"  ", "FI", 0.24},      // blank category: the default
		{"unknown", "", 0.24},   // category not in the table: the default
		{"reduced", "", 0.10},   // the category's rate
		{"Reduced", "", 0.10},   // case-insensitive
		{"reduced", "fi", 0.14}, // the region's own rate wins
		{"reduced", "SE", 0.10}, // region without its own rate: the category's
		{"books", "FI", 0},      // a zero rate is a rate, not "missing"
		{"unknown", "FI", 0.24}, // unknown in a region: the default
	} {
		assert.InDelta(t, tc.want, tax.Rate(tc.category, tc.region), 1e-9, "%s@%s", tc.category, tc.region)
	}
	assert.InDelta(t, 0.2, domain.FlatTax(0.2).Rate("reduced", "FI"), 1e-9)
}

func TestParseTaxRates(t *testing.T) {
	got, err := domain.ParseTaxRates(" reduced = 0.10 , Reduced@fi=0.14,books=0")
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{"reduced": 0.10, "reduced@FI": 0.14, "books": 0}, got)

	empty, err := domain.ParseTaxRates("  ")
	require.NoError(t, err)
	assert.Empty(t, empty)

	for _, bad := range []string{
		"reduced", "=0.1", "@FI=0.1", "reduced@=0.1", "a@b@c=0.1", "reduced=", "reduced=abc", "reduced=1.5",
		"reduced=0.1,", "reduced=0.1,Reduced=0.2", "reduced@FI=0.1,REDUCED@fi=0.2",
	} {
		_, err := domain.ParseTaxRates(bad)
		assert.Error(t, err, bad)
	}
}

var taxedPrices = map[string]domain.ListPrice{
	"std":  {OfferingID: "std", Amount: 100, Currency: "EUR"},
	"red":  {OfferingID: "red", Amount: 50, Currency: "EUR", TaxCategory: "reduced"},
	"zero": {OfferingID: "zero", Amount: 20, Currency: "EUR", TaxCategory: "books"},
	"free": {OfferingID: "free", Amount: 0, Currency: "EUR", TaxCategory: "reduced"},
}

var testTax = domain.TaxTable{Default: 0.24, Rates: map[string]float64{"reduced": 0.10, "books": 0, "reduced@FI": 0.14}}

// A cart of a standard and a reduced-rate offering is taxed per line: each item carries its
// rate and the tax is the sum of the tax of each rate's net.
func TestCalculate_MixedRatesTaxEachLine(t *testing.T) {
	got, err := domain.Calculate(session(
		domain.CartItem{ID: "i1", OfferingID: "std", Quantity: 1},
		domain.CartItem{ID: "i2", OfferingID: "red", Quantity: 2},
		domain.CartItem{ID: "i3", OfferingID: "zero", Quantity: 1},
	), taxedPrices, domain.TierStandard, nil, now, testTax)
	require.NoError(t, err)
	assert.InDelta(t, 0.24, got.Items[0].TaxRate, 1e-9)
	assert.InDelta(t, 0.10, got.Items[1].TaxRate, 1e-9)
	assert.InDelta(t, 0, got.Items[2].TaxRate, 1e-9)
	assert.InDelta(t, 220, got.NetAmount, 1e-9)
	assert.InDelta(t, 34, got.TaxAmount, 1e-9) // 24 + 10 + 0
	assert.InDelta(t, 254, got.TotalAmount, 1e-9)
	assert.InDelta(t, 0.1545, got.TaxRate, 1e-9) // effective: 34 / 220
}

func TestCalculate_AUniformReducedCartCarriesThatRate(t *testing.T) {
	got, err := domain.Calculate(session(
		domain.CartItem{ID: "i1", OfferingID: "red", Quantity: 1},
	), taxedPrices, domain.TierStandard, nil, now, testTax)
	require.NoError(t, err)
	assert.InDelta(t, 0.10, got.TaxRate, 1e-9)
	assert.InDelta(t, 5, got.TaxAmount, 1e-9)
	assert.InDelta(t, 55, got.TotalAmount, 1e-9)
}

// The tier discount comes off before tax, and the tax is on the discounted net of each rate.
func TestCalculate_MixedRatesTaxTheDiscountedNet(t *testing.T) {
	got, err := domain.Calculate(session(
		domain.CartItem{ID: "i1", OfferingID: "std", Quantity: 1},
		domain.CartItem{ID: "i2", OfferingID: "red", Quantity: 1},
	), taxedPrices, domain.TierVIP, nil, now, testTax)
	require.NoError(t, err)
	assert.InDelta(t, 120, got.NetAmount, 1e-9)  // 80 + 40
	assert.InDelta(t, 23.2, got.TaxAmount, 1e-9) // 19.2 + 4
	assert.InDelta(t, 143.2, got.TotalAmount, 1e-9)
}

// Half-cent rounding happens once per rate on that rate's net, like the tax lines of an invoice.
func TestCalculate_MixedRatesRoundHalfCentsPerRate(t *testing.T) {
	prices := map[string]domain.ListPrice{
		"a": {OfferingID: "a", Amount: 0.30, Currency: "EUR"},
		"b": {OfferingID: "b", Amount: 0.35, Currency: "EUR", TaxCategory: "low"},
		"c": {OfferingID: "c", Amount: 0.35, Currency: "EUR", TaxCategory: "low"},
	}
	tax := domain.TaxTable{Default: 0.25, Rates: map[string]float64{"low": 0.10}}
	got, err := domain.Calculate(session(
		domain.CartItem{ID: "i1", OfferingID: "a", Quantity: 1},
		domain.CartItem{ID: "i2", OfferingID: "b", Quantity: 1},
		domain.CartItem{ID: "i3", OfferingID: "c", Quantity: 1},
	), prices, domain.TierStandard, nil, now, tax)
	require.NoError(t, err)
	assert.InDelta(t, 1.00, got.NetAmount, 1e-9)
	// 0.30 x 25% = 0.075 -> 0.08; 0.70 x 10% = 0.07 -> 0.07 (rounding each 0.35 line would give 0.04 + 0.04).
	assert.InDelta(t, 0.15, got.TaxAmount, 1e-9)
	assert.InDelta(t, 1.15, got.TotalAmount, 1e-9)
}

func TestCalculate_TheRegionSelectsTheRate(t *testing.T) {
	s := session(domain.CartItem{ID: "i1", OfferingID: "red", Quantity: 1})
	s.Region = "FI"
	got, err := domain.Calculate(s, taxedPrices, domain.TierStandard, nil, now, testTax)
	require.NoError(t, err)
	assert.InDelta(t, 0.14, got.TaxRate, 1e-9)
	assert.InDelta(t, 7, got.TaxAmount, 1e-9)
}

// A cart that nets to zero has no effective rate to report.
func TestCalculate_MixedRatesWithAZeroNetHaveNoEffectiveRate(t *testing.T) {
	got, err := domain.Calculate(session(
		domain.CartItem{ID: "i1", OfferingID: "free", Quantity: 1},
		domain.CartItem{ID: "i2", OfferingID: "zero", Quantity: 1},
	), map[string]domain.ListPrice{
		"free": taxedPrices["free"],
		"zero": {OfferingID: "zero", Amount: 0, Currency: "EUR"},
	}, domain.TierStandard, nil, now, testTax)
	require.NoError(t, err)
	assert.Zero(t, got.NetAmount)
	assert.Zero(t, got.TaxRate)
	assert.Zero(t, got.TaxAmount)
}

var feePrices = map[string]domain.ListPrice{
	// A monthly 50 with a 99 install fee taxed at the default rate.
	"fiber": {OfferingID: "fiber", Amount: 50, Currency: "EUR", OneTime: &domain.OneTimeFee{Amount: 99, Currency: "EUR"}},
	// A reduced-rate monthly 20 with a 10 install fee in the zero-rate category.
	"mixed": {OfferingID: "mixed", Amount: 20, Currency: "EUR", TaxCategory: "reduced", OneTime: &domain.OneTimeFee{Amount: 10, Currency: "EUR", TaxCategory: "books"}},
	"usd":   {OfferingID: "usd", Amount: 20, Currency: "EUR", OneTime: &domain.OneTimeFee{Amount: 10, Currency: "USD"}},
	"plain": {OfferingID: "plain", Amount: 5, Currency: "EUR"},
	"zero":  {OfferingID: "zero", Amount: 5, Currency: "EUR", OneTime: &domain.OneTimeFee{Amount: 0, Currency: "EUR"}},
}

// The fee is its own price: the recurring unit price and the recurring total stay what they were.
func TestCalculate_OneTimeFeeIsASeparatePrice(t *testing.T) {
	got, err := domain.Calculate(session(domain.CartItem{ID: "i1", OfferingID: "fiber", Quantity: 2}), feePrices, domain.TierStandard, nil, now, domain.FlatTax(0.24))
	require.NoError(t, err)
	assert.InDelta(t, 50, got.Items[0].UnitPrice, 1e-9)
	assert.Equal(t, &domain.OneTimePrice{UnitPrice: 99, Currency: "EUR", TaxRate: 0.24, NetAmount: 198, TaxAmount: 47.52}, got.Items[0].OneTime)
	// The recurring total does not include the fee.
	assert.InDelta(t, 100, got.NetAmount, 1e-9)
	assert.InDelta(t, 24, got.TaxAmount, 1e-9)
	assert.InDelta(t, 124, got.TotalAmount, 1e-9)
	assert.Equal(t, &domain.OneTimeTotal{NetAmount: 198, TaxAmount: 47.52, TaxRate: 0.24, TotalAmount: 245.52, Currency: "EUR"}, got.OneTime)
}

// The install fee is charged per unit (TMF663/TMF622: an item's price is per unit, the line
// reflects the quantity; a oneTime price applies per product instance): the same offering on two
// cart lines of quantity 2 and 3 is 5 installs.
func TestCalculate_OneTimeFeeIsChargedPerUnitAcrossLines(t *testing.T) {
	got, err := domain.Calculate(session(
		domain.CartItem{ID: "i1", OfferingID: "fiber", Quantity: 2},
		domain.CartItem{ID: "i2", OfferingID: "fiber", Quantity: 3}), feePrices, domain.TierStandard, nil, now, domain.FlatTax(0))
	require.NoError(t, err)
	assert.InDelta(t, 99, got.Items[0].OneTime.UnitPrice, 1e-9)
	assert.InDelta(t, 198, got.Items[0].OneTime.NetAmount, 1e-9)
	assert.InDelta(t, 297, got.Items[1].OneTime.NetAmount, 1e-9)
	assert.InDelta(t, 495, got.OneTime.TotalAmount, 1e-9)
}

// The tier discount and campaigns never reduce the fee.
func TestCalculate_OneTimeFeeGetsNoTierDiscountAndNoCampaign(t *testing.T) {
	campaign := domain.Campaign{ID: "c", Name: "Spring", Percent: 50}
	got, err := domain.Calculate(session(domain.CartItem{ID: "i1", OfferingID: "fiber", Quantity: 1}), feePrices, domain.TierVIP, []domain.Campaign{campaign}, now, domain.FlatTax(0))
	require.NoError(t, err)
	assert.InDelta(t, 15, got.Items[0].UnitPrice, 1e-9) // 50 less 20% and 50%
	assert.InDelta(t, 99, got.Items[0].OneTime.UnitPrice, 1e-9)
	assert.InDelta(t, 99, got.OneTime.TotalAmount, 1e-9)
}

// VAT on the fee follows the fee price's own tax category, not the recurring price's.
func TestCalculate_OneTimeFeeIsTaxedAtItsOwnCategory(t *testing.T) {
	got, err := domain.Calculate(session(
		domain.CartItem{ID: "i1", OfferingID: "mixed", Quantity: 1},
		domain.CartItem{ID: "i2", OfferingID: "fiber", Quantity: 1},
	), feePrices, domain.TierStandard, nil, now, testTax)
	require.NoError(t, err)
	assert.InDelta(t, 0.10, got.Items[0].TaxRate, 1e-9)
	assert.InDelta(t, 0, got.Items[0].OneTime.TaxRate, 1e-9)
	assert.InDelta(t, 0.24, got.Items[1].OneTime.TaxRate, 1e-9)
	// Fees: 10 at 0 % and 99 at 24 % -> tax 23.76, effective rate 23.76 / 109.
	assert.InDelta(t, 109, got.OneTime.NetAmount, 1e-9)
	assert.InDelta(t, 23.76, got.OneTime.TaxAmount, 1e-9)
	assert.InDelta(t, 0.218, got.OneTime.TaxRate, 1e-9)
	assert.InDelta(t, 132.76, got.OneTime.TotalAmount, 1e-9)
	// The recurring side: 20 at 10 % and 50 at 24 %.
	assert.InDelta(t, 14, got.TaxAmount, 1e-9)
}

func TestCalculate_OneTimeFeeUsesTheRegionAndTheDefaultRate(t *testing.T) {
	prices := map[string]domain.ListPrice{"o": {OfferingID: "o", Amount: 1, Currency: "EUR", OneTime: &domain.OneTimeFee{Amount: 100, Currency: "EUR", TaxCategory: "reduced"}}}
	s := session(domain.CartItem{ID: "i1", OfferingID: "o", Quantity: 1})
	s.Region = "fi"
	got, err := domain.Calculate(s, prices, domain.TierStandard, nil, now, testTax)
	require.NoError(t, err)
	assert.InDelta(t, 14, got.OneTime.TaxAmount, 1e-9)
	prices["o"] = domain.ListPrice{OfferingID: "o", Amount: 1, Currency: "EUR", OneTime: &domain.OneTimeFee{Amount: 100, Currency: "EUR", TaxCategory: "unknown"}}
	got, err = domain.Calculate(session(domain.CartItem{ID: "i1", OfferingID: "o", Quantity: 1}), prices, domain.TierStandard, nil, now, testTax)
	require.NoError(t, err)
	assert.InDelta(t, 24, got.OneTime.TaxAmount, 1e-9)
}

func TestCalculate_OneTimeFeeIsRoundedToCents(t *testing.T) {
	prices := map[string]domain.ListPrice{"o": {OfferingID: "o", Amount: 1, Currency: "EUR", OneTime: &domain.OneTimeFee{Amount: 9.995, Currency: "EUR"}}}
	got, err := domain.Calculate(session(domain.CartItem{ID: "i1", OfferingID: "o", Quantity: 3}), prices, domain.TierStandard, nil, now, domain.FlatTax(0.1))
	require.NoError(t, err)
	assert.InDelta(t, 10, got.Items[0].OneTime.UnitPrice, 1e-9)
	assert.InDelta(t, 30, got.OneTime.NetAmount, 1e-9)
	assert.InDelta(t, 3, got.OneTime.TaxAmount, 1e-9)
}

// Without a fee (or a fee of zero) the answer carries no oneTime entry, and a fee on an item
// whose quantity is zero does not count.
func TestCalculate_NoOneTimeFeeMeansNoOneTimeEntry(t *testing.T) {
	got, err := domain.Calculate(session(
		domain.CartItem{ID: "i1", OfferingID: "plain", Quantity: 1},
		domain.CartItem{ID: "i2", OfferingID: "zero", Quantity: 1},
		domain.CartItem{ID: "i3", OfferingID: "fiber", Quantity: 0},
	), feePrices, domain.TierStandard, nil, now, domain.FlatTax(0))
	require.NoError(t, err)
	assert.Nil(t, got.OneTime)
	assert.Nil(t, got.Items[0].OneTime)
	assert.Nil(t, got.Items[1].OneTime)
}

// The fee's currency is the cart's currency: Pricing never converts, so a fee that cannot be
// totalled with the cart is dropped (with a WARN) and the recurring part is priced as before.
// A fee that is zero, rounds to zero or has no currency is dropped without ever failing the cart.
func TestCalculate_AnUnusableOneTimeFeeIsDroppedAndTheRecurringPartStillPrices(t *testing.T) {
	cases := map[string]*domain.OneTimeFee{
		"other currency":    {Amount: 10, Currency: "USD"},
		"empty currency":    {Amount: 10, Currency: ""},
		"zero":              {Amount: 0, Currency: "EUR"},
		"zero other cur":    {Amount: 0, Currency: "USD"},
		"zero empty cur":    {Amount: 0, Currency: ""},
		"rounds to zero":    {Amount: 0.004, Currency: "EUR"},
		"rounds to zero ex": {Amount: 0.004, Currency: "USD"},
	}
	for name, fee := range cases {
		t.Run(name, func(t *testing.T) {
			prices := map[string]domain.ListPrice{"o": {OfferingID: "o", Amount: 20, Currency: "EUR", OneTime: fee}}
			got, err := domain.Calculate(session(domain.CartItem{ID: "i1", OfferingID: "o", Quantity: 2}), prices, domain.TierStandard, nil, now, domain.FlatTax(0.1))
			require.NoError(t, err)
			assert.InDelta(t, 20, got.Items[0].UnitPrice, 1e-9)
			assert.InDelta(t, 40, got.NetAmount, 1e-9)
			assert.InDelta(t, 4, got.TaxAmount, 1e-9)
			assert.InDelta(t, 44, got.TotalAmount, 1e-9)
			assert.Nil(t, got.Items[0].OneTime)
			assert.Nil(t, got.OneTime)
		})
	}
}

func TestCalculate_DroppingAFeeInAnotherCurrencyKeepsTheOtherLinesFee(t *testing.T) {
	got, err := domain.Calculate(session(
		domain.CartItem{ID: "i1", OfferingID: "usd", Quantity: 1},
		domain.CartItem{ID: "i2", OfferingID: "fiber", Quantity: 1},
	), feePrices, domain.TierStandard, nil, now, domain.FlatTax(0))
	require.NoError(t, err)
	assert.Nil(t, got.Items[0].OneTime)
	require.NotNil(t, got.Items[1].OneTime)
	assert.InDelta(t, 99, got.OneTime.NetAmount, 1e-9)
}

// A fee that rounds to zero cents is no fee.
func TestCalculate_AOneTimeFeeThatRoundsToZeroIsNoFee(t *testing.T) {
	prices := map[string]domain.ListPrice{
		"a": {OfferingID: "a", Amount: 1, Currency: "EUR", OneTime: &domain.OneTimeFee{Amount: 0.004, Currency: "EUR"}},
	}
	got, err := domain.Calculate(session(domain.CartItem{ID: "i1", OfferingID: "a", Quantity: 1}), prices, domain.TierStandard, nil, now, testTax)
	require.NoError(t, err)
	assert.Nil(t, got.OneTime) // rounds to 0: no fee
}
