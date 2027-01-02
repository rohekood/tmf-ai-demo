package domain_test

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/rating/internal/core/domain"
)

// The checkout rounding contract (gap-025-invoicing-followups item 6): Rate runs on the golden
// carts in tests/contract/checkout-rounding.json (read by Pricing, the saga and Billing too). The
// items are written as the cart carries them after Pricing's answer; the per-line gross is what
// Rating records, and the checkout paid cartGrossCents for them.
func TestRate_LineGrossMatchesTheCheckoutRoundingContract(t *testing.T) {
	raw, err := os.ReadFile("../../../../../tests/contract/checkout-rounding.json")
	require.NoError(t, err)
	var f struct {
		Carts []struct {
			Name  string `json:"name"`
			Items []struct {
				ID             string  `json:"id"`
				UnitPrice      float64 `json:"unitPrice"`
				Quantity       int     `json:"quantity"`
				TaxRate        float64 `json:"taxRate"`
				LineNetCents   int64   `json:"lineNetCents"`
				LineTaxCents   int64   `json:"lineTaxCents"`
				LineGrossCents int64   `json:"lineGrossCents"`
			} `json:"items"`
			CartGrossCents int64 `json:"cartGrossCents"`
		} `json:"carts"`
	}
	require.NoError(t, json.Unmarshal(raw, &f))
	require.NotEmpty(t, f.Carts)
	for _, c := range f.Carts {
		t.Run(c.Name, func(t *testing.T) {
			var items []map[string]any
			for _, it := range c.Items {
				items = append(items, map[string]any{
					"id": it.ID, "offeringId": "off-" + it.ID, "quantity": it.Quantity, "currency": "EUR",
					"itemPrice": []map[string]any{{"priceType": "recurring", "unitPrice": it.UnitPrice, "currency": "EUR", "taxRate": it.TaxRate}},
				})
			}
			body, err := json.Marshal(items)
			require.NoError(t, err)
			charges, err := domain.Rate(event(string(body)), now)
			require.NoError(t, err)
			require.Len(t, charges, len(c.Items))
			for i, it := range c.Items {
				assert.Equal(t, it.LineNetCents, charges[i].Net, "line %s net", it.ID)
				assert.Equal(t, it.LineTaxCents, charges[i].Tax, "line %s tax", it.ID)
				assert.Equal(t, it.LineGrossCents, charges[i].Gross, "line %s gross", it.ID)
			}
		})
	}
}
