package domain_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/recommendation/internal/core/domain"
)

func off(id string, price float64, available bool, cats ...string) domain.Offering {
	return domain.Offering{ID: id, Name: "name-" + id, Categories: cats, Recurring: price, Currency: "EUR", Available: available}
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
		assert.NotEmpty(t, it.Reason)
	}
}

func TestAccessHolderGetsNextTierThenDevices(t *testing.T) {
	items := domain.Recommend(domain.Input{Customer: active("Standard"), Owned: []string{"fiber-500"}, Catalog: catalog}, 10)
	require.Equal(t, []string{"fiber-1000", "router", "router-pro"}, ids(items))
	assert.Equal(t, domain.TypeUpSell, items[0].Type)
	assert.Equal(t, domain.RuleNextTier, items[0].Rule)
	assert.Equal(t, domain.TypeCrossSell, items[1].Type)
	assert.Equal(t, domain.RuleDevice, items[1].Rule)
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
