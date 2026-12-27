package domain_test

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/resource-inventory/internal/core/domain"
)

var now = time.Date(2026, 12, 1, 10, 0, 0, 0, time.FixedZone("EET", 2*3600))

func TestValidState(t *testing.T) {
	for _, s := range []string{"reserved", "installed", "inService", "retired"} {
		assert.True(t, domain.ValidState(s), s)
	}
	for _, s := range []string{"", "active", "Reserved", "released"} {
		assert.False(t, domain.ValidState(s), s)
	}
}

func TestTMFStatusMapping(t *testing.T) {
	cases := []struct{ state, status, usage string }{
		{domain.StateReserved, "reserved", "idle"},
		{domain.StateInstalled, "standby", "idle"},
		{domain.StateInService, "available", "active"},
		{domain.StateRetired, "suspended", "idle"},
	}
	for _, c := range cases {
		assert.Equal(t, c.status, domain.ResourceStatus(c.state), c.state)
		assert.Equal(t, c.usage, domain.UsageState(c.state), c.state)
	}
}

func TestEventValidate(t *testing.T) {
	assert.NoError(t, domain.ResourceOrderEvent{ResourceOrderID: uuid.NewString()}.Validate())
	for _, id := range []string{"", "ro-1"} {
		err := domain.ResourceOrderEvent{ResourceOrderID: id}.Validate()
		assert.ErrorIs(t, err, domain.ErrInvalidEvent, id)
	}
}

func item(id, action, resID, name, spec string) domain.OrderItem {
	return domain.OrderItem{ID: id, Action: action, ResourceID: resID, ResourceName: name, SpecificationID: spec}
}

func TestResourcesOf_OneReservedResourcePerAddItem(t *testing.T) {
	orderID := uuid.NewString()
	evt := domain.ResourceOrderEvent{ResourceOrderID: orderID, ExternalID: "so:1", Items: []domain.OrderItem{
		item("1", "add", "p1", "OLT-01/1/1", "RS_PORT"),
		item("2", "delete", "", "", ""), // not an allocation: no resource, and no demand that it holds one
		item("3", "add", "p3", "ONT-0001", "RS_ONT"),
	}}

	got, err := domain.ResourcesOf(evt, domain.StateReserved, now)

	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.NotEqual(t, got[0].ID, got[1].ID)
	assert.NoError(t, uuid.Validate(got[0].ID))
	want := domain.Resource{
		ID: got[0].ID, ResourceOrderID: orderID, ResourceOrderItemID: "1", ExternalID: "so:1", PoolResourceID: "p1",
		Name: "OLT-01/1/1", SpecificationID: "RS_PORT", State: "reserved", CreatedAt: now.UTC(),
	}
	assert.Equal(t, want, got[0])
	assert.Equal(t, time.UTC, got[0].CreatedAt.Location())
	assert.Equal(t, "3", got[1].ResourceOrderItemID)
	assert.Equal(t, "ONT-0001", got[1].Name)
}

func TestResourcesOf_RetiredCarriesTheRetirementTime(t *testing.T) {
	evt := domain.ResourceOrderEvent{ResourceOrderID: uuid.NewString(), Items: []domain.OrderItem{item("1", "add", "p1", "n", "RS_PORT")}}

	got, err := domain.ResourcesOf(evt, domain.StateRetired, now)

	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "retired", got[0].State)
	require.NotNil(t, got[0].RetiredAt)
	assert.True(t, got[0].RetiredAt.Equal(now))
	assert.Equal(t, time.UTC, got[0].RetiredAt.Location())

	reserved, err := domain.ResourcesOf(evt, domain.StateReserved, now)
	require.NoError(t, err)
	assert.Nil(t, reserved[0].RetiredAt, "only a retired resource has a retirement time")
}

func TestResourcesOf_NoItemsNoResources(t *testing.T) {
	got, err := domain.ResourcesOf(domain.ResourceOrderEvent{ResourceOrderID: uuid.NewString()}, domain.StateReserved, now)
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestResourcesOf_InvalidItems(t *testing.T) {
	cases := map[string]domain.OrderItem{
		"no item id":         item("", "add", "p1", "n", "RS_PORT"),
		"no item id, delete": item("", "delete", "", "", ""),
		"no resource id":     item("1", "add", "", "n", "RS_PORT"),
		"no resource name":   item("1", "add", "p1", "", "RS_PORT"),
	}
	for name, it := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := domain.ResourcesOf(domain.ResourceOrderEvent{ResourceOrderID: uuid.NewString(), Items: []domain.OrderItem{it}}, domain.StateReserved, now)
			assert.True(t, errors.Is(err, domain.ErrInvalidEvent), "%v", err)
		})
	}
}

func TestServiceActivationEvent_Validate(t *testing.T) {
	assert.NoError(t, domain.ServiceActivationEvent{ExternalID: "so:1", State: "completed"}.Validate())
	for name, e := range map[string]domain.ServiceActivationEvent{
		"no externalId": {State: "completed"},
		"failed":        {ExternalID: "so:1", State: "failed"},
		"no state":      {ExternalID: "so:1"},
	} {
		assert.ErrorIs(t, e.Validate(), domain.ErrInvalidEvent, name)
	}
}
