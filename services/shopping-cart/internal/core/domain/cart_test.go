package domain_test

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"

	"tmf/services/shopping-cart/internal/core/domain"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCartItem_MarshalJSON(t *testing.T) {
	item := domain.CartItem{
		ID:         "item-1",
		CartID:     "cart-1",
		OfferingID: "off-1",
		Quantity:   2,
		UnitAmount: 100.50,
		Currency:   "EUR",
	}

	b, err := json.Marshal(item)
	assert.NoError(t, err)

	var result map[string]any
	err = json.Unmarshal(b, &result)
	assert.NoError(t, err)

	assert.Equal(t, "item-1", result["id"])
	assert.Equal(t, float64(2), result["quantity"])

	priceMap, ok := result["price"].(map[string]any)
	assert.True(t, ok)
	assert.Equal(t, 100.50, priceMap["amount"])
	assert.Equal(t, "EUR", priceMap["currency"])
}

func marshalMap(t *testing.T, v any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(b, &m))
	return m
}

// cartTotalPrice (TMF663) lists the recurring total and, only when the cart has a fee, a oneTime
// total next to it. The flat recurring fields stay as they were.
func TestCart_MarshalJSON_CartTotalPrice(t *testing.T) {
	cart := domain.Cart{
		ID: "c", TotalPriceAmount: 99.2, TotalNetAmount: 80, TotalTaxAmount: 19.2, TaxRate: 0.24, TotalPriceCurrency: "EUR",
		OneTimeAmount: 217.8, OneTimeNetAmount: 198, OneTimeTaxAmount: 19.8, OneTimeTaxRate: 0.1,
	}
	m := marshalMap(t, cart)
	assert.Equal(t, 99.2, m["totalPriceAmount"])
	assert.Equal(t, 80.0, m["totalNetAmount"])
	assert.Equal(t, 19.2, m["totalTaxAmount"])
	assert.Equal(t, 0.24, m["taxRate"])
	assert.NotContains(t, m, "oneTimeAmount", "the fee is only in cartTotalPrice, not a flat field a consumer could sum")

	totals := m["cartTotalPrice"].([]any)
	require.Len(t, totals, 2)
	assert.Equal(t, map[string]any{"priceType": "recurring", "amount": 99.2, "netAmount": 80.0, "taxAmount": 19.2, "taxRate": 0.24, "currency": "EUR"}, totals[0])
	assert.Equal(t, map[string]any{"priceType": "oneTime", "amount": 217.8, "netAmount": 198.0, "taxAmount": 19.8, "taxRate": 0.1, "currency": "EUR"}, totals[1])
}

func TestCart_MarshalJSON_NoFeeHasNoOneTimeEntry(t *testing.T) {
	m := marshalMap(t, domain.Cart{ID: "c", TotalPriceAmount: 48, TotalPriceCurrency: "EUR", Items: []domain.CartItem{{ID: "i", UnitAmount: 40, Currency: "EUR"}}})
	totals := m["cartTotalPrice"].([]any)
	require.Len(t, totals, 1)
	assert.Equal(t, "recurring", totals[0].(map[string]any)["priceType"])
	item := m["items"].([]any)[0].(map[string]any)
	prices := item["itemPrice"].([]any)
	require.Len(t, prices, 1, "an item without a fee has the recurring entry only")
	assert.Equal(t, map[string]any{"priceType": "recurring", "unitPrice": 40.0, "currency": "EUR"}, prices[0], "an unknown rate (nil) is omitted, never emitted as 0")
	assert.Contains(t, item, "price", "the flat recurring price stays")
}

func TestCartItem_MarshalJSON_ItemPrice(t *testing.T) {
	item := domain.CartItem{ID: "i", UnitAmount: 40, Currency: "EUR", TaxRate: fp(0.24), OneTimeUnitAmount: 99, OneTimeTaxRate: 0.1, OneTimeNetAmount: 198, OneTimeTaxAmount: 19.8}
	m := marshalMap(t, item)
	assert.Equal(t, map[string]any{"amount": 40.0, "currency": "EUR"}, m["price"])
	prices := m["itemPrice"].([]any)
	require.Len(t, prices, 2)
	assert.Equal(t, map[string]any{"priceType": "recurring", "unitPrice": 40.0, "currency": "EUR", "taxRate": 0.24}, prices[0], "the recurring entry carries the VAT rate Pricing answered, which Rating reads")
	assert.Equal(t, map[string]any{"priceType": "oneTime", "unitPrice": 99.0, "currency": "EUR", "taxRate": 0.1, "netAmount": 198.0, "taxAmount": 19.8}, prices[1])
}

// The domain must stay free of persistence and messaging frameworks
// (docs/ARCHITECTURE.md s.2.2, docs/architecture/POSTGRES_STANDARDS.md s.2).
// The pattern is recursive so future subpackages are covered too.
func TestDomainPackageHasNoInfrastructureDependencies(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "tmf/services/shopping-cart/internal/core/domain/...").CombinedOutput()
	require.NoError(t, err, string(out))
	for _, dep := range strings.Fields(string(out)) {
		for _, banned := range []string{"gorm.io", "amqp", "github.com/gin-gonic"} {
			assert.NotContains(t, dep, banned, "domain must not depend on %s", dep)
		}
	}
}

// A real 0% rate is a known rate: the recurring entry carries taxRate 0, which Rating accepts,
// unlike an unknown rate (omitted) that it dead-letters.
func TestCartItem_MarshalJSON_RealZeroTaxRateIsEmitted(t *testing.T) {
	m := marshalMap(t, domain.CartItem{ID: "i", UnitAmount: 40, Currency: "EUR", TaxRate: fp(0)})
	prices := m["itemPrice"].([]any)
	require.Len(t, prices, 1)
	assert.Equal(t, map[string]any{"priceType": "recurring", "unitPrice": 40.0, "currency": "EUR", "taxRate": 0.0}, prices[0])
}

// TMF622/TMF663: a discounted item carries the alterations as priceAlteration of the recurring
// itemPrice entry, each with a negative duty-free amount in the item's currency; the flat fields and
// an item without alterations are unchanged.
func TestCartItem_MarshalJSON_PriceAlteration(t *testing.T) {
	item := domain.CartItem{ID: "i", UnitAmount: 35, Currency: "EUR", TaxRate: fp(0.24), PriceAlterations: []domain.PriceAlteration{
		domain.NewPriceAlteration("VIP tier discount", -4, "EUR"), domain.NewPriceAlteration("Summer", -1.01, "EUR"),
	}}
	prices := marshalMap(t, item)["itemPrice"].([]any)
	require.Len(t, prices, 1)
	assert.Equal(t, map[string]any{
		"priceType": "recurring", "unitPrice": 35.0, "currency": "EUR", "taxRate": 0.24,
		"priceAlteration": []any{
			map[string]any{"name": "VIP tier discount", "priceType": "recurring", "price": map[string]any{"dutyFreeAmount": map[string]any{"unit": "EUR", "value": -4.0}}},
			map[string]any{"name": "Summer", "priceType": "recurring", "price": map[string]any{"dutyFreeAmount": map[string]any{"unit": "EUR", "value": -1.01}}},
		},
	}, prices[0])
	assert.NotContains(t, marshalMap(t, item), "priceAlterations", "no flat field")
}
