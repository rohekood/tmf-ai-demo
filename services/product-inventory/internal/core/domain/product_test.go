package domain_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/product-inventory/internal/core/domain"
)

var now = time.Date(2026, 12, 1, 10, 0, 0, 0, time.FixedZone("x", 3600))

func TestProductsOf_OneProductPerItemWithTheCustomerAndOffering(t *testing.T) {
	order := domain.Order{ID: "o1", SagaID: "s1", CustomerID: "c1",
		Items: []byte(`[{"id":"i1","offeringId":"off-1","quantity":3},{"id":"i2","offeringId":"off-2"}]`)}

	got, err := domain.ProductsOf(order, now)

	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, "i1", got[0].OrderItemID)
	assert.Equal(t, "off-1", got[0].OfferingID)
	assert.Equal(t, 3, got[0].Quantity)
	assert.Equal(t, 1, got[1].Quantity, "a missing quantity is one")
	for _, p := range got {
		assert.NotEmpty(t, p.ID)
		assert.Equal(t, "o1", p.OrderID)
		assert.Equal(t, "s1", p.SagaID)
		assert.Equal(t, "c1", p.CustomerID)
		assert.Equal(t, domain.StatusCreated, p.Status)
		assert.Equal(t, now.UTC(), p.CreatedAt)
	}
	assert.NotEqual(t, got[0].ID, got[1].ID)
}

func TestProductsOf_AnItemWithoutAnIdIsKeyedByItsPosition(t *testing.T) {
	got, err := domain.ProductsOf(domain.Order{ID: "o1", Items: []byte(`[{"offeringId":"a"},{"offeringId":"b"}]`)}, now)

	require.NoError(t, err)
	assert.Equal(t, "0", got[0].OrderItemID)
	assert.Equal(t, "1", got[1].OrderItemID)
}

func TestProductsOf_NoItemsYieldNoProducts(t *testing.T) {
	for _, items := range []string{"", "[]", "null"} {
		got, err := domain.ProductsOf(domain.Order{ID: "o1", Items: []byte(items)}, now)
		require.NoError(t, err, items)
		assert.Empty(t, got, items)
	}
}

func TestProductsOf_ItemsThatAreNotAListAreInvalid(t *testing.T) {
	_, err := domain.ProductsOf(domain.Order{ID: "o1", Items: []byte(`{"not":"a list"}`)}, now)

	require.Error(t, err)
	assert.True(t, errors.Is(err, domain.ErrInvalidEvent))
}

func TestOrderCompletedEvent_Validate(t *testing.T) {
	assert.NoError(t, domain.OrderCompletedEvent{OrderID: "0b1c1a52-6a43-4b0c-9a35-9f1d8f2f5a10"}.Validate())
	err := domain.OrderCompletedEvent{OrderID: "nope"}.Validate()
	require.Error(t, err)
	assert.True(t, errors.Is(err, domain.ErrInvalidEvent))
}

func TestPermanent(t *testing.T) {
	assert.True(t, domain.Permanent(domain.ErrInvalidEvent))
	assert.True(t, domain.Permanent(fmt.Errorf("read order: %w", domain.ErrOrderNotFound)))
	assert.False(t, domain.Permanent(errors.New("connection refused")))
	assert.False(t, domain.Permanent(nil))
}
