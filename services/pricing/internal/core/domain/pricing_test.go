package domain_test

import (
	"testing"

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
	), prices, domain.TierStandard)
	require.NoError(t, err)
	assert.Equal(t, "c1", got.CartID)
	assert.Equal(t, 4, got.ForVersion)
	assert.Equal(t, "EUR", got.Currency)
	assert.InDelta(t, 119.99, got.TotalAmount, 1e-9)
	require.Len(t, got.Items, 2)
	assert.Equal(t, domain.ItemPrice{ItemID: "i1", UnitPrice: 50, Currency: "EUR"}, got.Items[0])
}

func TestCalculate_TierDiscountIsListedAndRounded(t *testing.T) {
	got, err := domain.Calculate(session(domain.CartItem{ID: "i1", OfferingID: "o2", Quantity: 3}), prices, domain.TierVIP)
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
	), prices, domain.TierPremium)
	require.NoError(t, err)
	require.Len(t, got.Items, 1)
	assert.Equal(t, "i3", got.Items[0].ItemID)
	assert.InDelta(t, 45, got.TotalAmount, 1e-9)
}

func TestCalculate_Failures(t *testing.T) {
	_, err := domain.Calculate(session(), prices, domain.TierVIP)
	assert.ErrorIs(t, err, domain.ErrNothingToPrice)

	_, err = domain.Calculate(session(domain.CartItem{ID: "i1", OfferingID: "o1", Quantity: 0}), prices, domain.TierVIP)
	assert.ErrorIs(t, err, domain.ErrNothingToPrice)

	_, err = domain.Calculate(session(domain.CartItem{ID: "i1", OfferingID: "nope", Quantity: 1}), prices, domain.TierVIP)
	assert.ErrorIs(t, err, domain.ErrNoPrice)
	assert.ErrorContains(t, err, "nope")

	_, err = domain.Calculate(session(
		domain.CartItem{ID: "i1", OfferingID: "o1", Quantity: 1},
		domain.CartItem{ID: "i2", OfferingID: "o3", Quantity: 1},
	), prices, domain.TierVIP)
	assert.ErrorIs(t, err, domain.ErrMixedCurrency)
}
