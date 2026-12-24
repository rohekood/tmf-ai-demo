package usecase

import (
	"context"
	"errors"
	"testing"

	"tmf/services/qualification/internal/core/ports"

	"github.com/stretchr/testify/assert"
)

type mockCatalogPricingClient struct {
	offering *ports.Offering
	err      error
}

func (m *mockCatalogPricingClient) GetOffering(ctx context.Context, offeringID string) (*ports.Offering, error) {
	if m.err != nil {
		return nil, m.err
	}
	return m.offering, nil
}

// Qualification only shows the catalog list price; customer-tier discounts and tax are applied
// by services/pricing when the cart is priced.
func TestPricingCalculator_CalculateGenericPrice(t *testing.T) {
	ctx := context.Background()

	t.Run("returns the catalog base price untouched", func(t *testing.T) {
		calc := NewPricingCalculator(&mockCatalogPricingClient{
			offering: &ports.Offering{ID: "offer-1", Name: "Fiber 100", BasePrice: 19.99, Currency: "EUR"},
		})
		price, err := calc.CalculateGenericPrice(ctx, "offer-1")

		assert.NoError(t, err)
		assert.NotNil(t, price)
		assert.Equal(t, 19.99, price.Amount) // no discount, no rounding
		assert.Equal(t, "EUR", price.Currency)
		assert.False(t, price.TaxIncluded)
	})

	t.Run("catalog client error is propagated", func(t *testing.T) {
		calc := NewPricingCalculator(&mockCatalogPricingClient{err: errors.New("catalog service unavailable")})
		price, err := calc.CalculateGenericPrice(ctx, "offer-1")

		assert.Error(t, err)
		assert.Nil(t, price)
		assert.Contains(t, err.Error(), "catalog service unavailable")
	})
}
