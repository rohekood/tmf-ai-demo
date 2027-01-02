package usecase

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"testing"
)

// The checkout rounding contract (gap-025-invoicing-followups item 6): the saga's PAYMENT step runs
// against the golden carts in tests/contract/checkout-rounding.json, which Pricing, Rating and
// Billing read too. The cart's totalPriceAmount is Pricing's gross (cartGrossCents); the amount the
// saga sends to Account Payment must be exactly that, in cents, for every cart.
func TestAuthorizeCommandAmountMatchesTheCheckoutRoundingContract(t *testing.T) {
	raw, err := os.ReadFile("../../../../tests/contract/checkout-rounding.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Carts []struct {
			Name           string `json:"name"`
			CartGrossCents int64  `json:"cartGrossCents"`
		} `json:"carts"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Carts) == 0 {
		t.Fatal("the golden table has no carts")
	}
	for _, c := range f.Carts {
		t.Run(c.Name, func(t *testing.T) {
			cart := fmt.Sprintf(`{"totalPriceAmount":%s,"totalPriceCurrency":"EUR"}`, json.Number(fmt.Sprintf("%.2f", float64(c.CartGrossCents)/100)))
			cmd, _ := authorizeCommand(t, inventoryStep(cart, nil))
			value, ok := cmd["amount"].(map[string]any)["value"].(float64)
			if !ok {
				t.Fatalf("amount = %v, want a number", cmd["amount"])
			}
			if got := int64(math.Round(value * 100)); got != c.CartGrossCents {
				t.Errorf("the saga sends %d cents, the contract has Pricing's gross at %d", got, c.CartGrossCents)
			}
		})
	}
}
