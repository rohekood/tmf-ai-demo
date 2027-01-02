package domain_test

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/billing-invoicing/internal/core/domain"
)

// The checkout rounding contract (gap-025-invoicing-followups item 6): Rating's per-line charges
// of the golden carts in tests/contract/checkout-rounding.json (read by Pricing, the saga and
// Rating too) are billed, with a checkout payment of exactly the cart gross the saga sent to
// Account Payment. Every cart, whichever way its two roundings differ, must have its recurring
// lines counted as paid in full within RoundingBound, and the bill settled.
func TestSelect_CheckoutPaymentOfTheGoldenCartsPaysTheRecurringLines(t *testing.T) {
	raw, err := os.ReadFile("../../../../../tests/contract/checkout-rounding.json")
	require.NoError(t, err)
	var f struct {
		Carts []struct {
			Name  string `json:"name"`
			Items []struct {
				ID             string  `json:"id"`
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
	differed := 0
	for _, c := range f.Carts {
		t.Run(c.Name, func(t *testing.T) {
			var charges []domain.RatedCharge
			var lineGross int64
			for i, it := range c.Items {
				ch := rated(i + 1)
				ch.ItemID, ch.Quantity, ch.TaxRate = it.ID, "1", fmt.Sprintf("%.4f", it.TaxRate)
				ch.Net, ch.Tax, ch.Gross = domain.FormatMinor(it.LineNetCents), domain.FormatMinor(it.LineTaxCents), domain.FormatMinor(it.LineGrossCents)
				charges = append(charges, ch)
				lineGross += it.LineGrossCents
			}
			if lineGross != c.CartGrossCents {
				differed++
			}
			paid := domain.NewCheckoutPayments(map[string]string{"o1": "saga-1"}, []domain.Payment{
				{ID: "pay-1", CorrelatorID: "saga-1", Status: domain.PaymentDone, Currency: "EUR", Amount: c.CartGrossCents},
			}, nil)
			bills, held := domain.Select("c1", december(t), charges, nil, nil, paid, now, ids())
			require.Empty(t, held)
			require.Len(t, bills, 1)
			b := bills[0]
			diff := lineGross - c.CartGrossCents
			if diff < 0 {
				diff = -diff
			}
			assert.LessOrEqual(t, diff, domain.RoundingBound(b.Lines), "the lines drifted from the cart gross by more than the bound")
			assert.Equal(t, lineGross, b.Prepaid, "every recurring line counts as paid")
			assert.Zero(t, b.AmountDue())
			assert.Equal(t, domain.StateSettled, b.State)
		})
	}
	assert.Positive(t, differed, "the golden table must contain carts whose two roundings differ")
}
