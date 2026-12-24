package domain

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The offering-deleted wire format: deletedAt is the catalog's own delete time, and an event
// from before it existed (only {id}) still parses.
func TestProductOfferingDeletedEvent_Wire(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	b, err := json.Marshal(ProductOfferingDeletedEvent{ID: "o1", DeletedAt: at})
	require.NoError(t, err)
	assert.JSONEq(t, `{"id":"o1","deletedAt":"2026-12-01T10:00:00Z"}`, string(b))

	var old ProductOfferingDeletedEvent
	require.NoError(t, json.Unmarshal([]byte(`{"id":"o1"}`), &old))
	assert.Equal(t, "o1", old.ID)
	assert.True(t, old.DeletedAt.IsZero())
}

// The tax category rides on the price (TMF620 ProductOfferingPrice.tax[].taxCategory) in the
// create command and in the offering events Pricing consumes; an offering without one carries
// no tax key at all, and a taxRate sent by a client is not kept (Pricing owns the rates).
func TestProductOfferingPrice_TaxCategoryWire(t *testing.T) {
	var cmd ProductOfferingCreateEvent
	require.NoError(t, json.Unmarshal([]byte(`{"name":"n","productOfferingPrice":[
		{"priceType":"recurring","price":{"unit":"EUR","value":9},"tax":[{"taxCategory":"reduced","taxRate":0.1}]},
		{"priceType":"one_time","price":{"unit":"EUR","value":1}}]}`), &cmd))
	require.Len(t, cmd.Prices, 2)
	assert.Equal(t, []TaxItem{{TaxCategory: "reduced"}}, cmd.Prices[0].Tax)
	assert.Empty(t, cmd.Prices[1].Tax)

	for _, evt := range []any{
		ProductOfferingCreatedEvent{ProductOffering: &ProductOffering{ProductOfferingPrice: cmd.Prices}},
		ProductOfferingUpdatedEvent{ProductOffering: &ProductOffering{ProductOfferingPrice: cmd.Prices}},
	} {
		b, err := json.Marshal(evt)
		require.NoError(t, err)
		assert.Contains(t, string(b), `"tax":[{"taxCategory":"reduced"}]`)
		assert.Equal(t, 1, strings.Count(string(b), `"tax"`), "an offering without a category carries no tax key")
	}
}
