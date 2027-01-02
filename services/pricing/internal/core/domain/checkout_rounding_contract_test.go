package domain_test

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/pricing/internal/core/domain"
)

// The checkout rounding contract (gap-025-invoicing-followups item 6): tests/contract/checkout-rounding.json
// is read by this test (Pricing), by the Order Capture saga's (pocv), by Rating's and by Billing's,
// each running its real code against the same carts. Here: Pricing's cart gross is the figure the
// saga sends to Account Payment, and the items it answers are the ones Rating rates.
type roundingCart struct {
	Name  string `json:"name"`
	Items []struct {
		ID        string  `json:"id"`
		UnitPrice float64 `json:"unitPrice"`
		Quantity  int     `json:"quantity"`
		TaxRate   float64 `json:"taxRate"`
	} `json:"items"`
	CartGrossCents int64 `json:"cartGrossCents"`
}

func loadRoundingCarts(t *testing.T) []roundingCart {
	t.Helper()
	raw, err := os.ReadFile("../../../../../tests/contract/checkout-rounding.json")
	require.NoError(t, err)
	var f struct {
		Carts []roundingCart `json:"carts"`
	}
	require.NoError(t, json.Unmarshal(raw, &f))
	require.NotEmpty(t, f.Carts)
	return f.Carts
}

func TestCalculate_CartGrossMatchesTheCheckoutRoundingContract(t *testing.T) {
	for _, c := range loadRoundingCarts(t) {
		t.Run(c.Name, func(t *testing.T) {
			list := map[string]domain.ListPrice{}
			table := domain.TaxTable{Rates: map[string]float64{}}
			var items []domain.CartItem
			for _, it := range c.Items {
				category := fmt.Sprintf("vat-%g", it.TaxRate)
				table.Rates[category] = it.TaxRate
				list["off-"+it.ID] = domain.ListPrice{OfferingID: "off-" + it.ID, Amount: it.UnitPrice, Currency: "EUR", TaxCategory: category}
				items = append(items, domain.CartItem{ID: it.ID, OfferingID: "off-" + it.ID, Quantity: it.Quantity})
			}
			got, err := domain.Calculate(session(items...), list, domain.TierStandard, nil, now, table)
			require.NoError(t, err)
			assert.Equal(t, c.CartGrossCents, int64(math.Round(got.TotalAmount*100)), "the cart gross the saga charges")
			require.Len(t, got.Items, len(c.Items))
			for i, it := range c.Items {
				assert.Equal(t, it.UnitPrice, got.Items[i].UnitPrice, "the unit price Rating rates")
				assert.Equal(t, it.TaxRate, got.Items[i].TaxRate, "the VAT rate Rating rates")
			}
		})
	}
}
