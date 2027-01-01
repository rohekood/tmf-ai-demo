package domain_test

import (
	"encoding/json"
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

// The Fiber 1G bundle decomposes into CFS_HSI realised by RFS_GPON, as the catalog says.
func TestDecompose_Fiber1GBundleToCFSHSIAndRFSGPON(t *testing.T) {
	e := event(`[{"id":"item-7","offeringId":"PO_FIBER_1G_BUNDLE","quantity":1}]`)

	d, err := domain.Decompose(e, broadband(), now)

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
	assert.Empty(t, cfs.Service.ServiceCharacteristic, "no configuration: no matrix row applies")
	assert.Equal(t, []domain.OrderItemRelationship{{RelationshipType: "reliesOn", OrderItem: domain.OrderItemRef{ID: "item-7.2"}}}, cfs.Relationships)
	assert.Equal(t, "item-7.2", rfs.ID)
	assert.Equal(t, domain.ServiceSpecificationRef{ID: "RFS_GPON", ReferredType: domain.TypeRFS}, rfs.Service.ServiceSpecification)
	assert.Empty(t, rfs.Relationships)

	raw, err := json.Marshal(so)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"serviceOrderItem":[`)
	assert.Contains(t, string(raw), `"@referredType":"ResourceFacingServiceSpecification"`)
	assert.NotContains(t, string(raw), "serviceCharacteristic")
}

// The matrix of docs/ANALYSIS_BROADBAND.md s.5.2 rides on the CFS item, not the RFS items.
func TestDecompose_CarriesTheMatrixCharacteristicsOnTheCFSItem(t *testing.T) {
	e := event(`[{"id":"1","offeringId":"PO_FIBER_1G_BUNDLE",
		"productConfig":{"Speed":"1000","SLA":"BestEffort","Place":"Addr_55","Colour":"red"}}]`)

	d, err := domain.Decompose(e, broadband(), now)

	require.NoError(t, err)
	assert.Equal(t, []domain.ServiceCharacteristic{
		{Name: "ProfileID", Value: "PROFILE_1G_GOLD"}, {Name: "QoS", Value: "BE"}, {Name: "SiteID", Value: "Addr_55"},
	}, d.ServiceOrder.Items[0].Service.ServiceCharacteristic)
	assert.Empty(t, d.ServiceOrder.Items[1].Service.ServiceCharacteristic)
	raw, err := json.Marshal(d.ServiceOrder.Items[0])
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"serviceCharacteristic":[{"name":"ProfileID","value":"PROFILE_1G_GOLD"}`)
}

func TestDecompose_ItemsWithoutARuleAreUnmapped(t *testing.T) {
	// An item without an id is named by its position; without an offering it has no rule.
	e := event(`[{"offeringId":"PO_UNLINKED"},{"id":"b","offeringId":"PO_FIBER_SERVICE"},{"id":"c"}]`)

	d, err := domain.Decompose(e, broadband(), now)

	require.NoError(t, err)
	assert.Equal(t, []string{"0", "c"}, d.UnmappedItems)
	require.Len(t, d.ServiceOrder.Items, 2)
	assert.Equal(t, "b.1", d.ServiceOrder.Items[0].ID)
}

func TestDecompose_NoItems(t *testing.T) {
	for _, items := range []string{"", "[]", "null"} {
		d, err := domain.Decompose(event(items), broadband(), now)
		require.NoError(t, err, items)
		assert.NotNil(t, d.ServiceOrder.Items)
		assert.Empty(t, d.ServiceOrder.Items)
		assert.NotNil(t, d.UnmappedItems)
		assert.Empty(t, d.UnmappedItems)
	}
}

func TestDecompose_ItemsThatAreNotAListAreInvalid(t *testing.T) {
	_, err := domain.Decompose(event(`{"id":"x"}`), broadband(), now)
	assert.ErrorIs(t, err, domain.ErrInvalidEvent)
	_, err = domain.Decompose(event(`{"id":"x"}`), domain.NewCatalog(false, nil), now)
	assert.ErrorIs(t, err, domain.ErrInvalidEvent, "an order that can never be decomposed is not retried until the catalog loads")
}

// A catalog that was never loaded decomposes nothing: every offering would look unmapped.
func TestDecompose_ACatalogNotLoadedYetIsTransient(t *testing.T) {
	_, err := domain.Decompose(event(`[{"id":"1","offeringId":"PO_FIBER_1G_BUNDLE"}]`), domain.NewCatalog(false, nil), now)

	assert.ErrorIs(t, err, domain.ErrCatalogNotLoaded)
	assert.NotErrorIs(t, err, domain.ErrInvalidEvent)
}

// A CFS with several RFS numbers them after the CFS.
func TestDecompose_RuleWithSeveralRFS(t *testing.T) {
	c := domain.NewCatalog(true, []domain.ServiceSpec{
		{ID: "C", Type: domain.TypeCFS, LifecycleStatus: "Active", Offerings: []string{"o"}, Dependencies: []string{"R1", "R2"}},
		{ID: "R1", Type: domain.TypeRFS, LifecycleStatus: "Active"},
		{ID: "R2", Type: domain.TypeRFS, LifecycleStatus: "Active"},
	})

	d, err := domain.Decompose(event(`[{"id":"1","offeringId":"o"}]`), c, now)

	require.NoError(t, err)
	require.Len(t, d.ServiceOrder.Items, 3)
	assert.Equal(t, "1.3", d.ServiceOrder.Items[2].ID)
	assert.Len(t, d.ServiceOrder.Items[0].Relationships, 2)
}

// An RFS linked to an offering decomposes to one item with no relationships (RFS_CPE for a device).
func TestDecompose_AnOfferingLinkedToAnRFSYieldsAnRFSItem(t *testing.T) {
	c := domain.NewCatalog(true, []domain.ServiceSpec{
		{ID: "RFS_CPE", Type: domain.TypeRFS, LifecycleStatus: "Active", Offerings: []string{"PO_WIFI6_ROUTER"}}})

	d, err := domain.Decompose(event(`[{"id":"r","offeringId":"PO_WIFI6_ROUTER"}]`), c, now)

	require.NoError(t, err)
	require.Len(t, d.ServiceOrder.Items, 1)
	assert.Equal(t, domain.ServiceSpecificationRef{ID: "RFS_CPE", ReferredType: domain.TypeRFS}, d.ServiceOrder.Items[0].Service.ServiceSpecification)
	assert.Empty(t, d.ServiceOrder.Items[0].Relationships)
	assert.Empty(t, d.UnmappedItems)
}

func TestDecompose_ADeleteItemTakesDownTheServicesItsProductWasSoldWith(t *testing.T) {
	e := event(`[{"id":"1","action":"delete","offeringId":"PO_FIBER_1G_BUNDLE","product":{"id":"p1"},"originalOrderId":"o-sold","originalItemId":"item-7"}]`)

	d, err := domain.Decompose(e, broadband(), now)

	require.NoError(t, err)
	assert.Empty(t, d.UnmappedItems)
	require.Len(t, d.ServiceOrder.Items, 2)
	cfs, rfs := d.ServiceOrder.Items[0], d.ServiceOrder.Items[1]
	assert.Equal(t, "1.1", cfs.ID)
	assert.Equal(t, "delete", cfs.Action)
	assert.Equal(t, "1", cfs.ProductOrderItemID)
	assert.Equal(t, &domain.ItemTarget{OrderID: "o-sold", ItemID: "item-7.1"}, cfs.Terminates)
	assert.Equal(t, domain.ServiceSpecificationRef{ID: "CFS_HSI", ReferredType: domain.TypeCFS}, cfs.Service.ServiceSpecification)
	assert.Empty(t, cfs.Relationships)
	assert.Equal(t, "1.2", rfs.ID)
	assert.Equal(t, &domain.ItemTarget{OrderID: "o-sold", ItemID: "item-7.2"}, rfs.Terminates, "the same numbering as the sale's service items")
	assert.Equal(t, domain.ServiceSpecificationRef{ID: "RFS_GPON", ReferredType: domain.TypeRFS}, rfs.Service.ServiceSpecification)

	raw, err := json.Marshal(d.ServiceOrder)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"terminates":{"orderId":"o-sold","itemId":"item-7.1"}`)
}

func TestDecompose_AnAddItemHasNoTarget(t *testing.T) {
	d, err := domain.Decompose(event(`[{"id":"i","offeringId":"PO_FIBER_1G_BUNDLE"}]`), broadband(), now)
	require.NoError(t, err)
	assert.Nil(t, d.ServiceOrder.Items[0].Terminates)
}

func TestDecompose_ADeleteItemWithoutARuleIsUnmappedAndOneThatNamesNothingIsInvalid(t *testing.T) {
	d, err := domain.Decompose(event(`[{"id":"1","action":"delete","offeringId":"PO_UNKNOWN","originalOrderId":"o","originalItemId":"i"}]`), broadband(), now)
	require.NoError(t, err)
	assert.Equal(t, []string{"1"}, d.UnmappedItems)
	assert.Empty(t, d.ServiceOrder.Items)

	for _, items := range []string{
		`[{"id":"1","action":"delete","offeringId":"PO_FIBER_1G_BUNDLE","originalItemId":"i"}]`,
		`[{"id":"1","action":"delete","offeringId":"PO_FIBER_1G_BUNDLE","originalOrderId":"o"}]`,
	} {
		_, err := domain.Decompose(event(items), broadband(), now)
		assert.ErrorIs(t, err, domain.ErrInvalidEvent, items)
	}
}

func TestDecomposition_AnonymisedReplacesTheCustomerAndStripsThePlaceId(t *testing.T) {
	siteChar := domain.ServiceCharacteristic{Name: domain.SiteIDCharacteristic, Value: "place-1"}
	qos := domain.ServiceCharacteristic{Name: "QoS", Value: "BE"}
	d := domain.Decomposition{
		ID: "d1", OrderID: "o1", SagaID: "s1", CustomerID: "cust",
		ServiceOrder: domain.ServiceOrder{OrderID: "o1", CustomerID: "cust", Items: []domain.ServiceOrderItem{
			{ID: "1.1", Service: domain.ServiceRefOrValue{ServiceCharacteristic: []domain.ServiceCharacteristic{qos, siteChar}}},
			{ID: "1.2", Service: domain.ServiceRefOrValue{ServiceCharacteristic: []domain.ServiceCharacteristic{siteChar}}},
			{ID: "1.3"},
		}},
	}

	got := d.Anonymised("erased-x")

	assert.Equal(t, "erased-x", got.CustomerID)
	assert.Equal(t, "erased-x", got.ServiceOrder.CustomerID)
	assert.Equal(t, []domain.ServiceCharacteristic{qos}, got.ServiceOrder.Items[0].Service.ServiceCharacteristic)
	assert.Empty(t, got.ServiceOrder.Items[1].Service.ServiceCharacteristic)
	assert.Nil(t, got.ServiceOrder.Items[2].Service.ServiceCharacteristic)
	assert.Equal(t, "o1", got.OrderID)
	raw, err := json.Marshal(got.ServiceOrder)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "place-1")
	assert.NotContains(t, string(raw), "cust\"")
	assert.Equal(t, "cust", d.CustomerID, "the original is left as it was")
	assert.Len(t, d.ServiceOrder.Items[0].Service.ServiceCharacteristic, 2)
}
