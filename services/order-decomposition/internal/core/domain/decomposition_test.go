package domain_test

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/order-decomposition/internal/core/domain"
)

var now = time.Date(2026, 12, 24, 10, 0, 0, 123456789, time.UTC)

func event(items string) domain.OrderCompletedEvent {
	return domain.OrderCompletedEvent{SagaID: "saga-1", OrderID: uuid.NewString(), CustomerID: "cust-1", Items: []byte(items)}
}

func TestValidate(t *testing.T) {
	assert.NoError(t, event("[]").Validate())
	err := domain.OrderCompletedEvent{OrderID: "nope"}.Validate()
	assert.ErrorIs(t, err, domain.ErrInvalidEvent)
}

func TestDefaultRules(t *testing.T) {
	rules := domain.DefaultRules("generated-1")
	for _, id := range []string{"PO_FIBER_1G_BUNDLE", "PO_FIBER_SERVICE", "generated-1"} {
		require.Contains(t, rules, id)
		assert.Equal(t, domain.Rule{
			CFS: domain.ServiceRef{ID: "CFS_HSI", Type: domain.TypeCFS},
			RFS: []domain.ServiceRef{{ID: "RFS_GPON", Type: domain.TypeRFS}},
		}, rules[id])
	}
	assert.NotContains(t, rules, "PO_WIFI6_ROUTER")
	// The shared list is not extended by the extra ids.
	assert.Len(t, domain.FiberOfferingIDs, 2)
}

// The Fiber 1G bundle decomposes into CFS_HSI realised by RFS_GPON.
func TestDecompose_Fiber1GBundleToCFSHSIAndRFSGPON(t *testing.T) {
	e := event(`[{"id":"item-7","offeringId":"PO_FIBER_1G_BUNDLE","quantity":1}]`)

	d, err := domain.Decompose(e, domain.DefaultRules(), now)

	require.NoError(t, err)
	assert.NotEmpty(t, d.ID)
	assert.Equal(t, e.OrderID, d.OrderID)
	assert.Equal(t, now.Truncate(time.Microsecond), d.CreatedAt)
	assert.Empty(t, d.UnmappedItems)
	so := d.ServiceOrder
	assert.Equal(t, e.OrderID, so.ExternalID)
	assert.Equal(t, e.OrderID, so.OrderID)
	assert.Equal(t, "saga-1", so.SagaID)
	assert.Equal(t, "cust-1", so.CustomerID)
	require.Len(t, so.Items, 2)
	cfs, rfs := so.Items[0], so.Items[1]
	assert.Equal(t, "item-7.1", cfs.ID)
	assert.Equal(t, "add", cfs.Action)
	assert.Equal(t, "item-7", cfs.ProductOrderItemID)
	assert.Equal(t, "PO_FIBER_1G_BUNDLE", cfs.OfferingID)
	assert.Equal(t, domain.ServiceSpecificationRef{ID: "CFS_HSI", ReferredType: domain.TypeCFS}, cfs.Service.ServiceSpecification)
	assert.Equal(t, []domain.OrderItemRelationship{{RelationshipType: "reliesOn", OrderItem: domain.OrderItemRef{ID: "item-7.2"}}}, cfs.Relationships)
	assert.Equal(t, "item-7.2", rfs.ID)
	assert.Equal(t, domain.ServiceSpecificationRef{ID: "RFS_GPON", ReferredType: domain.TypeRFS}, rfs.Service.ServiceSpecification)
	assert.Empty(t, rfs.Relationships)

	raw, err := json.Marshal(so)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"serviceOrderItem":[`)
	assert.Contains(t, string(raw), `"@referredType":"ResourceFacingServiceSpecification"`)
}

func TestDecompose_ItemsWithoutARuleAreUnmapped(t *testing.T) {
	// An item without an id is named by its position; without an offering it has no rule.
	e := event(`[{"offeringId":"PO_WIFI6_ROUTER"},{"id":"b","offeringId":"PO_FIBER_SERVICE"},{"id":"c"}]`)

	d, err := domain.Decompose(e, domain.DefaultRules(), now)

	require.NoError(t, err)
	assert.Equal(t, []string{"0", "c"}, d.UnmappedItems)
	require.Len(t, d.ServiceOrder.Items, 2)
	assert.Equal(t, "b.1", d.ServiceOrder.Items[0].ID)
}

func TestDecompose_NoItems(t *testing.T) {
	for _, items := range []string{"", "[]", "null"} {
		d, err := domain.Decompose(event(items), domain.DefaultRules(), now)
		require.NoError(t, err, items)
		assert.NotNil(t, d.ServiceOrder.Items)
		assert.Empty(t, d.ServiceOrder.Items)
		assert.NotNil(t, d.UnmappedItems)
		assert.Empty(t, d.UnmappedItems)
	}
}

func TestDecompose_ItemsThatAreNotAListAreInvalid(t *testing.T) {
	_, err := domain.Decompose(event(`{"id":"x"}`), domain.DefaultRules(), now)
	assert.ErrorIs(t, err, domain.ErrInvalidEvent)
	assert.True(t, errors.Is(err, domain.ErrInvalidEvent))
}

// A rule with several resource facing services numbers them after the CFS.
func TestDecompose_RuleWithSeveralRFS(t *testing.T) {
	rules := domain.Rules{"o": {
		CFS: domain.ServiceRef{ID: "C", Type: domain.TypeCFS},
		RFS: []domain.ServiceRef{{ID: "R1", Type: domain.TypeRFS}, {ID: "R2", Type: domain.TypeRFS}},
	}}

	d, err := domain.Decompose(event(`[{"id":"1","offeringId":"o"}]`), rules, now)

	require.NoError(t, err)
	require.Len(t, d.ServiceOrder.Items, 3)
	assert.Equal(t, "1.3", d.ServiceOrder.Items[2].ID)
	assert.Len(t, d.ServiceOrder.Items[0].Relationships, 2)
}
