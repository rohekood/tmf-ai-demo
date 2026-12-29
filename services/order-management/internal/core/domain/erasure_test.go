package domain_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/order-management/internal/core/domain"
)

const tombstone = "erased-6f9619ff-8b86-4011-b42d-00c04fc964ff"

func decode(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(b, &m))
	return m
}

// The legal record keeps what was sold and for how much; the customer link becomes the tombstone and
// the place, the free text and the configuration (which can carry either) are gone.
func TestAnonymiseCart_KeepsItemsAndTotalsAndDropsEverythingElse(t *testing.T) {
	cart := []byte(`{
	  "id": "cart-1", "customerId": "c-1", "status": "Closed", "version": 3,
	  "totalPriceAmount": 49.9, "totalNetAmount": 40, "totalTaxAmount": 9.9, "taxRate": 0.24, "totalPriceCurrency": "EUR",
	  "cartTotalPrice": [{"priceType": "recurring", "amount": 49.9}],
	  "sagaId": "s-1", "note": "leave it at the back door", "address": {"street": "Main 1"},
	  "items": [
	    {"id": "i-1", "cartId": "cart-1", "offeringId": "o-1", "quantity": 2, "unitAmount": 24.95, "currency": "EUR",
	     "itemPrice": [{"priceType": "recurring", "unitPrice": 24.95}], "price": {"amount": 24.95},
	     "productConfig": {"placeId": "geo-9", "comment": "call Mr Smith"}, "installNote": "x"}
	  ]}`)

	got := decode(t, domain.AnonymiseCart(cart, tombstone))

	assert.Equal(t, tombstone, got["customerId"])
	assert.Equal(t, "cart-1", got["id"])
	assert.EqualValues(t, 49.9, got["totalPriceAmount"])
	assert.NotNil(t, got["cartTotalPrice"])
	for _, k := range []string{"note", "address", "sagaId"} {
		assert.NotContains(t, got, k)
	}
	items := got["items"].([]any)
	require.Len(t, items, 1)
	item := items[0].(map[string]any)
	assert.Equal(t, "o-1", item["offeringId"])
	assert.EqualValues(t, 2, item["quantity"])
	assert.NotNil(t, item["itemPrice"])
	assert.NotContains(t, item, "productConfig")
	assert.NotContains(t, item, "installNote")
}

// A termination order's document: the product ids and the dates stay, the free-text note goes.
func TestAnonymiseCart_Termination(t *testing.T) {
	cart := []byte(`{"terminationDate": "2026-12-01T10:00:00Z", "note": "moving to Spain",
	  "items": [{"id": "1", "action": "delete", "product": {"id": "p-1", "owner": "Mr Smith"}, "offeringId": "o-1",
	             "originalOrderId": "x", "originalItemId": "y"}]}`)

	got := decode(t, domain.AnonymiseCart(cart, tombstone))

	assert.Equal(t, "2026-12-01T10:00:00Z", got["terminationDate"])
	assert.NotContains(t, got, "note")
	item := got["items"].([]any)[0].(map[string]any)
	assert.Equal(t, map[string]any{"id": "p-1"}, item["product"])
	assert.Equal(t, "delete", item["action"])
	assert.Equal(t, "x", item["originalOrderId"])
}

// Anything that is not the expected shape is dropped, never copied through.
func TestAnonymiseCart_UnexpectedShapes(t *testing.T) {
	assert.JSONEq(t, `{}`, string(domain.AnonymiseCart([]byte(`"just text"`), tombstone)))
	assert.JSONEq(t, `{}`, string(domain.AnonymiseCart(nil, tombstone)))
	assert.JSONEq(t, `{"customerId":"`+tombstone+`"}`, string(domain.AnonymiseCart([]byte(`{"items": "oops", "note": "n"}`), tombstone)))
	got := decode(t, domain.AnonymiseCart([]byte(`{"items": ["text", {"id": "1", "product": "p-1"}, {"product": {"id": 7}}]}`), tombstone))
	items := got["items"].([]any)
	require.Len(t, items, 2, "a non-object item is dropped")
	assert.Equal(t, map[string]any{"id": "1"}, items[0], "a product that is not an object is dropped")
	assert.Equal(t, map[string]any{"product": map[string]any{}}, items[1], "a non-string product id is dropped")
}
