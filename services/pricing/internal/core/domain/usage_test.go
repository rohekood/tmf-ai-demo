package domain_test

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/pricing/internal/core/domain"
)

const (
	offering = "11111111-1111-4111-8111-111111111111"
	customer = "22222222-2222-4222-8222-222222222222"
)

var usageDate = time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

func quote(unit string, qty int64, tier string, campaigns []domain.Campaign, tax domain.TaxTable) domain.UsageQuote {
	return domain.QuoteUsage(
		domain.UsagePrice{UsageType: "data", UnitAmount: unit, Currency: "EUR", TaxCategory: "reduced"},
		domain.UsageQuery{CustomerID: customer, OfferingID: offering, UsageType: "data", Quantity: qty, Date: usageDate},
		tier, "", campaigns, tax)
}

var vat24 = domain.TaxTable{Default: 0.24, Rates: map[string]float64{"reduced": 0.10}}

func TestQuoteUsage_PricesTheWholeQuantityAndRoundsOnce(t *testing.T) {
	// 0.0005 per MB x 1500 MB = 0.75; a per-unit rounding would have given 0.00 or 1.50.
	q := quote("0.000500", 1500, "Standard", nil, vat24)
	assert.Equal(t, domain.UsageQuote{Currency: "EUR", NetAmount: "0.75", TaxAmount: "0.08", TaxRate: "0.1"}, q)

	// 1 unit of 0.004 is below a cent: rounded once on the whole quantity (0.004 x 3 = 0.012 -> 0.01).
	assert.Equal(t, "0.01", quote("0.004000", 3, "Standard", nil, vat24).NetAmount)
	// half a cent rounds up (0.005 x 1).
	assert.Equal(t, "0.01", quote("0.005000", 1, "Standard", nil, vat24).NetAmount)
	assert.Equal(t, "0.00", quote("0.004900", 1, "Standard", nil, vat24).NetAmount)
}

func TestQuoteUsage_TaxIsRoundedFromTheRoundedNet(t *testing.T) {
	// net 0.35 at 10% is 0.035: a half cent that binary floats hold below; exact arithmetic gives 0.04.
	q := quote("0.350000", 1, "Standard", nil, vat24)
	assert.Equal(t, "0.35", q.NetAmount)
	assert.Equal(t, "0.04", q.TaxAmount)
}

func TestQuoteUsage_TierAndCampaignsAddUpAndNeverGoBelowZero(t *testing.T) {
	from := usageDate.Add(-time.Hour)
	until := usageDate.Add(time.Hour)
	campaigns := []domain.Campaign{
		{ID: "a", Percent: 10, OfferingIDs: []string{offering}, ValidFrom: from, ValidTo: until},
		{ID: "b", Percent: 5, ValidFrom: from},                                                 // every offering
		{ID: "c", Percent: 50, OfferingIDs: []string{"other"}},                                 // another offering
		{ID: "d", Percent: 50, ValidFrom: usageDate.Add(time.Minute)},                          // not started at the usage date
		{ID: "e", Percent: 50, ValidFrom: from.Add(-2 * time.Hour), ValidTo: usageDate.Add(0)}, // ended at the usage date
	}
	// VIP 20% + 10% + 5% = 35% off 100.00.
	q := quote("1.000000", 100, "VIP", campaigns, domain.FlatTax(0))
	assert.Equal(t, "65.00", q.NetAmount)
	assert.Equal(t, "0.00", q.TaxAmount)
	assert.Equal(t, "0", q.TaxRate)

	over := []domain.Campaign{{ID: "x", Percent: 90}, {ID: "y", Percent: 90}}
	assert.Equal(t, "0.00", quote("1.000000", 100, "VIP", over, domain.FlatTax(0.24)).NetAmount, "capped at 100%")
	assert.Equal(t, "0.00", quote("1.000000", 100, "VIP", over, domain.FlatTax(0.24)).TaxAmount)
}

func TestQuoteUsage_UsesTheCategoryRateOrTheDefault(t *testing.T) {
	p := domain.UsagePrice{UsageType: "data", UnitAmount: "10.000000", Currency: "EUR"}
	q := domain.UsageQuery{OfferingID: offering, Quantity: 1, Date: usageDate}
	assert.Equal(t, "2.40", domain.QuoteUsage(p, q, "Standard", "", nil, vat24).TaxAmount, "no category: the default")
	p.TaxCategory = "Reduced"
	assert.Equal(t, "1.00", domain.QuoteUsage(p, q, "Standard", "", nil, vat24).TaxAmount)
}

func TestQuoteUsage_UsesTheRegionRate(t *testing.T) {
	p := domain.UsagePrice{UsageType: "data", UnitAmount: "10.000000", Currency: "EUR", TaxCategory: "reduced"}
	q := domain.UsageQuery{OfferingID: offering, Quantity: 1, Date: usageDate}
	table := domain.TaxTable{Default: 0.24, Rates: map[string]float64{"reduced": 0.10, "reduced@EE": 0.09}}
	assert.Equal(t, "0.90", domain.QuoteUsage(p, q, "Standard", "ee", nil, table).TaxAmount)
	assert.Equal(t, "1.00", domain.QuoteUsage(p, q, "Standard", "LV", nil, table).TaxAmount, "another region: the category's rate")
	assert.Equal(t, "1.00", domain.QuoteUsage(p, q, "Standard", "", nil, table).TaxAmount)
}

func TestQuoteUsage_LargeQuantitiesDoNotOverflow(t *testing.T) {
	q := quote("99999999.999999", domain.MaxUsageQuantity, "Standard", nil, domain.FlatTax(0.24))
	assert.Equal(t, "99999999999999000000.00", q.NetAmount)
	assert.Equal(t, "23999999999999760000.00", q.TaxAmount)
}

func TestParseUsageAmount(t *testing.T) {
	for in, want := range map[string]string{"0.0005": "0.000500", "2": "2.000000", "0": "0.000000", " 1.5 ": "1.500000", "1e-3": "0.001000", "99999999.999999": "99999999.999999"} {
		got, err := domain.ParseUsageAmount(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, in := range []string{"", "x", "-1", "0.0000001", "100000000", "1e9"} {
		_, err := domain.ParseUsageAmount(in)
		assert.Error(t, err, in)
	}
}

func TestValidUsageType(t *testing.T) {
	for _, ok := range []string{"data", "sms.out", "Voice_min-1", "0"} {
		assert.True(t, domain.ValidUsageType(ok), ok)
	}
	long := make([]byte, domain.MaxUsageTypeLen+1)
	for i := range long {
		long[i] = 'a'
	}
	for _, bad := range []string{"", "-x", ".x", "a b", "a/b", string(long)} {
		assert.False(t, domain.ValidUsageType(bad), bad)
	}
	assert.True(t, domain.ValidUsageType(string(long[:domain.MaxUsageTypeLen])))
}

func TestUsageQuery_Validate(t *testing.T) {
	ok := domain.UsageQuery{CustomerID: customer, OfferingID: offering, UsageType: "data", Quantity: 1, Date: usageDate}
	require.NoError(t, ok.Validate())
	for name, mutate := range map[string]func(*domain.UsageQuery){
		"customer":  func(q *domain.UsageQuery) { q.CustomerID = "cust-1" },
		"offering":  func(q *domain.UsageQuery) { q.OfferingID = "" },
		"type":      func(q *domain.UsageQuery) { q.UsageType = "no good" },
		"quantity0": func(q *domain.UsageQuery) { q.Quantity = 0 },
		"quantity+": func(q *domain.UsageQuery) { q.Quantity = domain.MaxUsageQuantity + 1 },
		"date":      func(q *domain.UsageQuery) { q.Date = time.Time{} },
	} {
		q := ok
		mutate(&q)
		err := q.Validate()
		assert.True(t, errors.Is(err, domain.ErrInvalidUsageQuery), name)
	}
}
