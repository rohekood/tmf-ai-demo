package domain

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidationError(t *testing.T) {
	err := NewValidationError("name is required")
	assert.EqualError(t, err, "invalid input: name is required")
	assert.True(t, errors.Is(err, ErrInvalidInput))
	assert.False(t, errors.Is(err, ErrNotFound))

	var ve *ValidationError
	require.True(t, errors.As(err, &ve))
	assert.Equal(t, "name is required", ve.Detail)
}

func TestValidate_FieldLevelDetail(t *testing.T) {
	tests := []struct {
		name   string
		err    error
		detail string
	}{
		{"catalog", (&Catalog{}).Validate(), "name is required"},
		{"category", (&Category{}).Validate(), "name is required"},
		{"spec name", (&ProductSpecification{ProductNumber: "x"}).Validate(), "name is required"},
		{"spec number", (&ProductSpecification{Name: "x"}).Validate(), "productNumber is required"},
		{"offering name", (&ProductOffering{}).Validate(), "name is required"},
		{"offering status", (&ProductOffering{Name: "x", LifecycleStatus: "bogus"}).Validate(), "lifecycleStatus is invalid"},
		{"offering price", (&ProductOffering{Name: "x", LifecycleStatus: LifecycleStatusDraft,
			ProductOfferingPrice: []ProductOfferingPrice{{Price: Money{Value: -1, Unit: "EUR"}}}}).Validate(), "price must not be negative"},
		{"offering currency", (&ProductOffering{Name: "x", LifecycleStatus: LifecycleStatusDraft,
			ProductOfferingPrice: []ProductOfferingPrice{{Price: Money{Value: 1}}}}).Validate(), "price currency is required"},
		{"fee currency", (&ProductOffering{Name: "x", LifecycleStatus: LifecycleStatusDraft,
			ProductOfferingPrice: []ProductOfferingPrice{
				{PriceType: "one_time", Price: Money{Value: 99, Unit: "USD"}},
				{PriceType: "usage", Price: Money{Value: 1, Unit: "USD"}},
				{PriceType: "recurring", Price: Money{Value: 1, Unit: "EUR"}}}}).Validate(), "one_time price currency must be the recurring price currency EUR"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Error(t, tc.err)
			assert.True(t, errors.Is(tc.err, ErrInvalidInput))
			assert.EqualError(t, tc.err, "invalid input: "+tc.detail)
		})
	}
}

// A fee in the recurring price's currency, and a one_time price on an offering without a
// recurring price (nothing to totalise it with), are valid.
func TestValidate_FeeCurrency(t *testing.T) {
	o := &ProductOffering{Name: "x", LifecycleStatus: LifecycleStatusDraft, ProductOfferingPrice: []ProductOfferingPrice{
		{PriceType: "recurring", Price: Money{Value: 1, Unit: "EUR"}},
		{PriceType: "one_time", Price: Money{Value: 99, Unit: "EUR"}}}}
	assert.NoError(t, o.Validate())
	o.ProductOfferingPrice = []ProductOfferingPrice{{PriceType: "one_time", Price: Money{Value: 99, Unit: "USD"}}}
	assert.NoError(t, o.Validate())
}
