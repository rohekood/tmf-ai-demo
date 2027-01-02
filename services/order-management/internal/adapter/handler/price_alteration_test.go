package handler_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/order-management/internal/adapter/handler"
	"tmf/services/order-management/internal/core/domain"
)

// The order stores the cart as received and reads it back unchanged: the priceAlteration on the
// recurring itemPrice entry (TMF622 orderItemPrice) reaches the order item untouched, amounts as
// Pricing rounded them.
func TestRest_AnOrderItemKeepsThePriceAlterationOfItsRecurringPrice(t *testing.T) {
	cart := `{"items":[{"offeringId":"x","quantity":1,"itemPrice":[{"priceType":"recurring","unitPrice":35,"currency":"EUR","priceAlteration":[
		{"name":"Summer","priceType":"recurring","price":{"dutyFreeAmount":{"unit":"EUR","value":-1.01}}}]}]}]}`
	uc := &fakeUC{order: domain.ProductOrder{ID: "o1", State: domain.StateAcknowledged, Cart: []byte(cart)}}

	_, body := get(t, rest(uc), handler.BasePath+"/o1")

	var got struct {
		Items []struct {
			ItemPrice []struct {
				PriceAlteration []map[string]any `json:"priceAlteration"`
			} `json:"itemPrice"`
		} `json:"productOrderItem"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &got))
	require.Len(t, got.Items, 1)
	alt := got.Items[0].ItemPrice[0].PriceAlteration
	require.Len(t, alt, 1)
	assert.Equal(t, "Summer", alt[0]["name"])
	assert.Equal(t, map[string]any{"dutyFreeAmount": map[string]any{"unit": "EUR", "value": -1.01}}, alt[0]["price"])
}
