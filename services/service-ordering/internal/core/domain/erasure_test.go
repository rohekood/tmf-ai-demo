package domain_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"tmf/pkg/erasure"
	"tmf/services/service-ordering/internal/core/domain"
)

func TestIsPlaceCharacteristic(t *testing.T) {
	for _, n := range []string{"SiteID", "siteid", "SITEID", "Place", "place"} {
		assert.True(t, domain.IsPlaceCharacteristic(n), n)
	}
	for _, n := range []string{"ProfileID", "QoS", "", "SiteID2"} {
		assert.False(t, domain.IsPlaceCharacteristic(n), n)
	}
}

func TestCanonicalCustomerID(t *testing.T) {
	assert.Equal(t, "0a1b2c3d-0000-4000-8000-abcdef012345", domain.CanonicalCustomerID(" 0A1B2C3D-0000-4000-8000-ABCDEF012345 "))
	assert.Equal(t, "cust-1", domain.CanonicalCustomerID("cust-1"))
}

func TestOrderRequestAnonymised_StripsThePlaceAndKeepsTheRest(t *testing.T) {
	r := domain.OrderRequest{ExternalID: "e", CustomerID: "c1", Items: []domain.ItemRequest{
		{ID: "a", Characteristics: []domain.Characteristic{{Name: "SiteID", Value: "place-1"}, {Name: "QoS", Value: "BE"}, {Name: "place", Value: "p"}}},
		{ID: "b"},
	}}

	got := r.Anonymised("erased-x")

	assert.Equal(t, "erased-x", got.CustomerID)
	assert.Equal(t, []domain.Characteristic{{Name: "QoS", Value: "BE"}}, got.Items[0].Characteristics)
	assert.Empty(t, got.Items[1].Characteristics)
	assert.Equal(t, "c1", r.CustomerID, "the request is not changed")
	assert.Len(t, r.Items[0].Characteristics, 3, "nor are its items")
}

func TestOrderIsAnonymised(t *testing.T) {
	assert.True(t, domain.Order{CustomerID: erasure.NewTombstoneID()}.IsAnonymised())
	assert.False(t, domain.Order{CustomerID: "cust-1"}.IsAnonymised())
}

func TestErasureResult(t *testing.T) {
	assert.False(t, domain.ErasureResult{}.Found())
	for _, r := range []domain.ErasureResult{{Orders: 1}, {Items: 1}, {AuditRows: 1}, {OutboxRows: 1}} {
		assert.True(t, r.Found())
	}
	assert.Equal(t, map[string]int64{"service_orders": 1, "service_order_items": 2, "audit.logged_actions": 3, "outbox_events": 4},
		domain.ErasureResult{Orders: 1, Items: 2, AuditRows: 3, OutboxRows: 4}.Counts())
}
