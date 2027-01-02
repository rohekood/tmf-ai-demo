package domain_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/recommendation/internal/core/domain"
)

func off(id string, price float64, available bool, cats ...string) domain.Offering {
	return domain.Offering{ID: id, Name: "name-" + id, Categories: cats, Recurring: price, Currency: "EUR", Priced: true, Available: available}
}

// The demo catalog: two access lines, a premium one, a router and a retired line.
var catalog = []domain.Offering{
	off("fiber-500", 29.9, true, "Internet", "Fiber"),
	off("fiber-1000", 49.9, true, "Internet", "Fiber"),
	off("fiber-2500", 79.9, true, "fiber"),
	off("router", 4.9, true, "Devices"),
	off("router-pro", 9.9, true, "DEVICES"),
	off("fiber-retired", 39.9, false, "Fiber"),
	off("router-draft", 1.9, false, "Devices"),
	off("tv", 12, true, "Television"),
}

func active(tier string) domain.Customer {
	return domain.Customer{ID: "c1", Tier: tier, Status: "Active"}
}

func ids(items []domain.Item) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.Offering.ID
	}
	return out
}

func TestOfferingCategories(t *testing.T) {
	assert.True(t, off("a", 1, true, "fiber").IsAccess())
	assert.True(t, off("a", 1, true, "INTERNET").IsAccess())
	assert.False(t, off("a", 1, true, "Devices").IsAccess())
	assert.True(t, off("a", 1, true, "devices").IsDevice())
	assert.False(t, off("a", 1, true).IsDevice())
	assert.False(t, off("a", 1, true, "x").InCategory("Fiber"))
}

func TestNewCustomerGetsStarterAccessCheapestFirst(t *testing.T) {
	items := domain.Recommend(domain.Input{Customer: active("Standard"), Catalog: catalog}, 10)
	assert.Equal(t, []string{"fiber-500", "fiber-1000", "fiber-2500"}, ids(items))
	for _, it := range items {
		assert.Equal(t, domain.TypeAcquisition, it.Type)
		assert.Equal(t, domain.RuleStarterAccess, it.Rule)
		assert.Equal(t, "You have no internet access product yet", it.Reason)
		assert.NotEmpty(t, it.Reason)
	}
}

func TestAccessHolderGetsNextTierThenDevices(t *testing.T) {
	items := domain.Recommend(domain.Input{Customer: active("Standard"), Owned: []string{"fiber-500"}, Catalog: catalog}, 10)
	require.Equal(t, []string{"fiber-1000", "router", "router-pro"}, ids(items))
	assert.Equal(t, domain.TypeUpSell, items[0].Type)
	assert.Equal(t, domain.RuleNextTier, items[0].Rule)
	assert.Equal(t, "The next access tier above the one you have", items[0].Reason)
	assert.Equal(t, domain.TypeCrossSell, items[1].Type)
	assert.Equal(t, domain.RuleDevice, items[1].Rule)
	assert.Equal(t, "You have internet access but no device", items[1].Reason)
}

func TestUnknownTierIsTreatedAsStandard(t *testing.T) {
	items := domain.Recommend(domain.Input{Customer: active(""), Owned: []string{"fiber-500"}, Catalog: catalog}, 1)
	assert.Equal(t, []string{"fiber-1000"}, ids(items))
}

func TestPremiumAndVIPGetTheTopTier(t *testing.T) {
	for _, tier := range []string{"Premium", "VIP"} {
		items := domain.Recommend(domain.Input{Customer: active(tier), Owned: []string{"fiber-500"}, Catalog: catalog}, 1)
		require.Len(t, items, 1, tier)
		assert.Equal(t, "fiber-2500", items[0].Offering.ID)
		assert.Equal(t, domain.RulePremiumTier, items[0].Rule)
		assert.Contains(t, items[0].Reason, tier)
	}
}

func TestNoUpSellFromTheTopTier(t *testing.T) {
	items := domain.Recommend(domain.Input{Customer: active("VIP"), Owned: []string{"fiber-2500"}, Catalog: catalog}, 10)
	assert.Equal(t, []string{"router", "router-pro"}, ids(items))
}

func TestDeviceHolderGetsNoDeviceCrossSell(t *testing.T) {
	items := domain.Recommend(domain.Input{Customer: active("Standard"), Owned: []string{"fiber-1000", "router"}, Catalog: catalog}, 10)
	assert.Equal(t, []string{"fiber-2500"}, ids(items))
}

func TestHoldingEverythingGetsNothing(t *testing.T) {
	items := domain.Recommend(domain.Input{Customer: active("Standard"), Owned: []string{"fiber-2500", "router"}, Catalog: catalog}, 10)
	assert.Empty(t, items)
}

func TestHeldRetiredAccessStillCountsAsHeld(t *testing.T) {
	// fiber-retired is not available, but holding it means the customer has access.
	items := domain.Recommend(domain.Input{Customer: active("Standard"), Owned: []string{"fiber-retired"}, Catalog: catalog}, 10)
	assert.Equal(t, []string{"fiber-1000", "fiber-2500", "router", "router-pro"}[:1], ids(items)[:1])
	assert.Equal(t, domain.TypeUpSell, items[0].Type)
	assert.NotContains(t, ids(items), "fiber-retired")
}

func TestOwnedIdOutsideTheCatalogIsIgnored(t *testing.T) {
	items := domain.Recommend(domain.Input{Customer: active("Standard"), Owned: []string{"ghost"}, Catalog: catalog}, 1)
	assert.Equal(t, []string{"fiber-500"}, ids(items))
	assert.Equal(t, domain.TypeAcquisition, items[0].Type)
}

func TestDeviceOnlyHolderIsStillAnAcquisition(t *testing.T) {
	items := domain.Recommend(domain.Input{Customer: active("Standard"), Owned: []string{"router"}, Catalog: catalog}, 1)
	assert.Equal(t, domain.RuleStarterAccess, items[0].Rule)
}

func TestLimitTruncatesAndNonPositiveLimitIsEmpty(t *testing.T) {
	in := domain.Input{Customer: active("Standard"), Owned: []string{"fiber-500"}, Catalog: catalog}
	assert.Equal(t, []string{"fiber-1000", "router"}, ids(domain.Recommend(in, 2)))
	assert.Nil(t, domain.Recommend(in, 0))
	assert.Nil(t, domain.Recommend(in, -1))
}

func TestInactiveCustomerGetsNothing(t *testing.T) {
	for _, status := range []string{"Suspended", "Closed", ""} {
		c := domain.Customer{ID: "c1", Status: status}
		assert.Nil(t, domain.Recommend(domain.Input{Customer: c, Catalog: catalog}, 10), status)
	}
}

func TestTiesBreakByIdAndTheOrderIsDeterministic(t *testing.T) {
	cat := []domain.Offering{off("b", 10, true, "Fiber"), off("a", 10, true, "Fiber"), off("c", 5, true, "Fiber")}
	in := domain.Input{Customer: active("Standard"), Catalog: cat}
	assert.Equal(t, []string{"c", "a", "b"}, ids(domain.Recommend(in, 10)))
	assert.Equal(t, ids(domain.Recommend(in, 10)), ids(domain.Recommend(in, 10)))
}

func TestInputIsNotMutated(t *testing.T) {
	cat := []domain.Offering{off("b", 10, true, "Fiber"), off("a", 5, true, "Fiber")}
	domain.Recommend(domain.Input{Customer: active("Standard"), Catalog: cat}, 10)
	assert.Equal(t, "b", cat[0].ID)
}

func offIn(id, currency string, price float64, cats ...string) domain.Offering {
	o := off(id, price, true, cats...)
	o.Currency = currency
	return o
}

func unpriced(id string, cats ...string) domain.Offering {
	o := off(id, 0, true, cats...)
	o.Priced = false
	return o
}

func TestUnpricedOfferingsAreNeverRecommended(t *testing.T) {
	cat := append([]domain.Offering{unpriced("free-line", "Fiber"), unpriced("free-router", "Devices")}, catalog...)
	// Acquisition: the unpriced line is not the starter offer.
	assert.Equal(t, []string{"fiber-500", "fiber-1000", "fiber-2500"}, ids(domain.Recommend(domain.Input{Customer: active("Standard"), Catalog: cat}, 10)))
	// Up-sell and cross-sell skip it too.
	items := domain.Recommend(domain.Input{Customer: active("Standard"), Owned: []string{"fiber-500"}, Catalog: cat}, 10)
	assert.Equal(t, []string{"fiber-1000", "router", "router-pro"}, ids(items))
}

func TestHeldUnpricedAccessCountsAsHeldButGivesNoUpSellBaseline(t *testing.T) {
	cat := append([]domain.Offering{unpriced("legacy", "Fiber")}, catalog...)
	items := domain.Recommend(domain.Input{Customer: active("Standard"), Owned: []string{"legacy"}, Catalog: cat}, 10)
	// Holds access (no starter offer), cannot be compared (no up-sell), still gets devices.
	assert.Equal(t, []string{"router", "router-pro"}, ids(items))
	assert.Equal(t, domain.TypeCrossSell, items[0].Type)
}

func TestUpSellComparesOnlyWithinTheHeldCurrency(t *testing.T) {
	cat := []domain.Offering{
		offIn("eur-low", "EUR", 30, "Fiber"),
		offIn("usd-cheap", "USD", 35, "Fiber"), // dearer by raw value, other currency
		offIn("eur-mid", "EUR", 50, "Fiber"),
		offIn("usd-high", "usd", 900, "Fiber"),
		offIn("eur-top", "EUR", 80, "Fiber"),
	}
	next := domain.Recommend(domain.Input{Customer: active("Standard"), Owned: []string{"eur-low"}, Catalog: cat}, 1)
	assert.Equal(t, []string{"eur-mid"}, ids(next))
	top := domain.Recommend(domain.Input{Customer: active("VIP"), Owned: []string{"eur-low"}, Catalog: cat}, 1)
	assert.Equal(t, []string{"eur-top"}, ids(top))
	// Held in USD: the EUR lines are not comparable.
	usd := domain.Recommend(domain.Input{Customer: active("Standard"), Owned: []string{"usd-cheap"}, Catalog: cat}, 1)
	assert.Equal(t, []string{"usd-high"}, ids(usd))
	// Nothing dearer in the held currency: no up-sell although other currencies have bigger numbers.
	none := domain.Recommend(domain.Input{Customer: active("Standard"), Owned: []string{"eur-top"}, Catalog: cat}, 10)
	assert.Empty(t, none)
}

func TestHeldInSeveralCurrenciesUsesTheFirstCurrencyAlphabetically(t *testing.T) {
	cat := []domain.Offering{
		offIn("usd-1", "USD", 10, "Fiber"), offIn("usd-2", "USD", 20, "Fiber"),
		offIn("eur-1", "EUR", 100, "Fiber"), offIn("eur-2", "EUR", 200, "Fiber"), offIn("eur-0", "EUR", 50, "Fiber"),
	}
	items := domain.Recommend(domain.Input{Customer: active("Standard"), Owned: []string{"usd-1", "eur-0", "eur-1"}, Catalog: cat}, 1)
	assert.Equal(t, []string{"eur-2"}, ids(items))
}

func TestListsAreRankedPerCurrency(t *testing.T) {
	cat := []domain.Offering{
		offIn("usd-a", "USD", 5, "Fiber"), offIn("eur-b", "EUR", 90, "Fiber"), offIn("eur-a", "EUR", 40, "Fiber"),
		offIn("usd-r", "USD", 1, "Devices"), offIn("eur-r", "EUR", 7, "Devices"),
	}
	assert.Equal(t, []string{"eur-a", "eur-b", "usd-a"}, ids(domain.Recommend(domain.Input{Customer: active("Standard"), Catalog: cat}, 10)))
	held := append(cat, offIn("held", "EUR", 1, "Fiber"))
	items := domain.Recommend(domain.Input{Customer: active("Standard"), Owned: []string{"held"}, Catalog: held}, 10)
	assert.Equal(t, []string{"eur-a", "eur-r", "usd-r"}, ids(items))
}

func TestTierMatchIsCaseInsensitiveAndReasonUsesTheCanonicalName(t *testing.T) {
	for tier, canonical := range map[string]string{"premium": "Premium", "PREMIUM": "Premium", "vip": "VIP", "Vip": "VIP", "VIP": "VIP"} {
		items := domain.Recommend(domain.Input{Customer: active(tier), Owned: []string{"fiber-500"}, Catalog: catalog}, 1)
		require.Len(t, items, 1, tier)
		assert.Equal(t, domain.RulePremiumTier, items[0].Rule, tier)
		assert.Equal(t, "fiber-2500", items[0].Offering.ID, tier)
		assert.Equal(t, "As a "+canonical+" customer you are offered the top access tier", items[0].Reason, tier)
	}
	items := domain.Recommend(domain.Input{Customer: active("standard"), Owned: []string{"fiber-500"}, Catalog: catalog}, 1)
	assert.Equal(t, domain.RuleNextTier, items[0].Rule)
}

// A price without a currency cannot be compared with any other: the offering is treated as
// unpriced. It is never recommended (it would otherwise sort before every real currency) and a
// held one gives no up-sell baseline (it would otherwise win "first currency alphabetically").
func TestOfferingWithoutCurrencyIsTreatedAsUnpriced(t *testing.T) {
	noCur := func(id string, price float64, cat string) domain.Offering {
		return domain.Offering{ID: id, Categories: []string{cat}, Recurring: price, Currency: "", Priced: true, Available: true}
	}
	blank := noCur("blank-line", 1, "Fiber")
	blank.Currency = "  "
	cat := append([]domain.Offering{noCur("nocur-line", 1, "Fiber"), blank, noCur("nocur-router", 1, "Devices")}, catalog...)

	acq := domain.Recommend(domain.Input{Customer: active("Standard"), Catalog: cat}, 10)
	assert.Equal(t, []string{"fiber-500", "fiber-1000", "fiber-2500"}, ids(acq))
	items := domain.Recommend(domain.Input{Customer: active("Standard"), Owned: []string{"fiber-500"}, Catalog: cat}, 10)
	assert.Equal(t, []string{"fiber-1000", "router", "router-pro"}, ids(items))

	// Held without a currency: counts as held access, but is not the baseline even next to a priced one.
	held := domain.Recommend(domain.Input{Customer: active("Standard"), Owned: []string{"nocur-line", "fiber-1000"}, Catalog: cat}, 1)
	assert.Equal(t, []string{"fiber-2500"}, ids(held))
	only := domain.Recommend(domain.Input{Customer: active("Standard"), Owned: []string{"nocur-line"}, Catalog: cat}, 10)
	assert.Equal(t, []string{"router", "router-pro"}, ids(only))
}
