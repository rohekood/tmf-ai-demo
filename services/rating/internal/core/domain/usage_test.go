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

var usageNow = time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC)

func usageRecord() domain.UsageRecord {
	return domain.UsageRecord{
		ID: uuid.NewString(), CustomerID: "cust-1", OfferingID: "off-1", Type: "data", Quantity: 1500,
		Date: time.Date(2026, 12, 30, 23, 59, 59, 123456789, time.UTC),
	}
}

func num(s string) *json.Number { n := json.Number(s); return &n }

func TestUsageRecord_Validate(t *testing.T) {
	require.NoError(t, usageRecord().Validate())

	for name, mutate := range map[string]func(*domain.UsageRecord){
		"id is no uuid":        func(u *domain.UsageRecord) { u.ID = "x" },
		"no customer":          func(u *domain.UsageRecord) { u.CustomerID = "" },
		"customer too long":    func(u *domain.UsageRecord) { u.CustomerID = strings.Repeat("c", 129) },
		"no offering":          func(u *domain.UsageRecord) { u.OfferingID = "" },
		"offering too long":    func(u *domain.UsageRecord) { u.OfferingID = strings.Repeat("o", 129) },
		"no usage type":        func(u *domain.UsageRecord) { u.Type = "" },
		"usage type bad chars": func(u *domain.UsageRecord) { u.Type = "da ta" },
		"usage type too long":  func(u *domain.UsageRecord) { u.Type = strings.Repeat("d", 65) },
		"zero quantity":        func(u *domain.UsageRecord) { u.Quantity = 0 },
		"huge quantity":        func(u *domain.UsageRecord) { u.Quantity = domain.MaxUsageQuantity + 1 },
		"no date":              func(u *domain.UsageRecord) { u.Date = time.Time{} },
	} {
		u := usageRecord()
		mutate(&u)
		assert.ErrorIs(t, u.Validate(), domain.ErrInvalidUsage, name)
	}
	u := usageRecord()
	u.Quantity = domain.MaxUsageQuantity
	assert.NoError(t, u.Validate(), "the bound itself is valid")
}

func TestRateUsage_StoresPricingsAnswerAsIs(t *testing.T) {
	u := usageRecord()
	c, err := domain.RateUsage(u, domain.UsagePriceAnswer{
		Currency: "EUR", NetAmount: num("12.345"), TaxAmount: num("2.47"), TaxRate: num("0.2"),
	}, usageNow)

	require.NoError(t, err)
	assert.NotEmpty(t, c.ID)
	assert.Equal(t, domain.TypeUsage, c.Type)
	assert.Equal(t, u.ID, c.UsageID)
	assert.Equal(t, "data", c.UsageType)
	assert.Equal(t, "cust-1", c.CustomerID)
	assert.Equal(t, "off-1", c.OfferingID)
	assert.Empty(t, c.OrderID)
	assert.Empty(t, c.ItemKey)
	assert.EqualValues(t, 1500, c.Quantity)
	assert.EqualValues(t, 1235, c.Net, "rounded half up to cents")
	assert.EqualValues(t, 247, c.Tax, "Pricing's tax amount is authoritative")
	assert.EqualValues(t, 1482, c.Gross)
	assert.Equal(t, "0.2000", c.TaxRate)
	assert.Equal(t, "EUR", c.Currency)
	assert.Equal(t, usageNow, c.RatedAt)
	assert.Equal(t, time.Date(2026, 12, 30, 23, 59, 59, 123456000, time.UTC), c.UsageDate, "kept to the microsecond the database stores")
	assert.True(t, u.Same(c))
}

func TestRateUsage_FreeUsageIsAZeroChargeThatIsAlreadyBilled(t *testing.T) {
	// No taxRate is needed for a free answer, and its tax is ignored.
	u := usageRecord()
	c, err := domain.RateUsage(u, domain.UsagePriceAnswer{
		Currency: "EUR", NetAmount: num("0.004"), TaxAmount: num("0.01"),
	}, usageNow)
	require.NoError(t, err)
	assert.True(t, c.Free())
	assert.True(t, c.Billed, "nothing to bill")
	assert.Zero(t, c.Tax)
	assert.Zero(t, c.Gross)
	assert.Equal(t, "0.0000", c.TaxRate)
	assert.True(t, u.Same(c), "kept so a redelivery is recognised")

	paid, err := domain.RateUsage(u, domain.UsagePriceAnswer{
		Currency: "EUR", NetAmount: num("1"), TaxAmount: num("0.2"), TaxRate: num("0.2")}, usageNow)
	require.NoError(t, err)
	assert.False(t, paid.Free())
	assert.False(t, domain.Charge{Type: domain.TypeRecurring}.Free(), "an order charge is never free usage")
}

func TestRateUsage_RefusesAnAnswerItCannotRead(t *testing.T) {
	good := func() domain.UsagePriceAnswer {
		return domain.UsagePriceAnswer{Currency: "EUR", NetAmount: num("10"), TaxAmount: num("2"), TaxRate: num("0.2")}
	}
	for name, mutate := range map[string]func(*domain.UsagePriceAnswer){
		"no currency":        func(a *domain.UsagePriceAnswer) { a.Currency = "" },
		"lower case":         func(a *domain.UsagePriceAnswer) { a.Currency = "eur" },
		"no net":             func(a *domain.UsagePriceAnswer) { a.NetAmount = nil },
		"no tax amount":      func(a *domain.UsagePriceAnswer) { a.TaxAmount = nil },
		"negative net":       func(a *domain.UsagePriceAnswer) { a.NetAmount = num("-1") },
		"net not a number":   func(a *domain.UsagePriceAnswer) { a.NetAmount = num("abc") },
		"negative tax":       func(a *domain.UsagePriceAnswer) { a.TaxAmount = num("-1") },
		"tax not a number":   func(a *domain.UsagePriceAnswer) { a.TaxAmount = num("abc") },
		"no rate":            func(a *domain.UsagePriceAnswer) { a.TaxRate = nil },
		"rate above one":     func(a *domain.UsagePriceAnswer) { a.TaxRate = num("1.5") },
		"gross out of range": func(a *domain.UsagePriceAnswer) { a.NetAmount, a.TaxAmount = num("999999999.99"), num("1") },
	} {
		a := good()
		mutate(&a)
		_, err := domain.RateUsage(usageRecord(), a, usageNow)
		assert.ErrorIs(t, err, domain.ErrPriceUnavailable, name)
	}
}

func TestUsageRecord_SameDetectsAReusedID(t *testing.T) {
	u := usageRecord()
	c, err := domain.RateUsage(u, domain.UsagePriceAnswer{Currency: "EUR", NetAmount: num("1"), TaxAmount: num("0.2"), TaxRate: num("0.2")}, usageNow)
	require.NoError(t, err)
	for name, mutate := range map[string]func(*domain.UsageRecord){
		"customer": func(u *domain.UsageRecord) { u.CustomerID = "other" },
		"offering": func(u *domain.UsageRecord) { u.OfferingID = "other" },
		"type":     func(u *domain.UsageRecord) { u.Type = "voice" },
		"quantity": func(u *domain.UsageRecord) { u.Quantity++ },
		"date":     func(u *domain.UsageRecord) { u.Date = u.Date.Add(time.Second) },
	} {
		other := u
		mutate(&other)
		assert.False(t, other.Same(c), name)
	}
}
