package domain_test

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/product-inventory/internal/core/domain"
)

var now = time.Date(2026, 12, 1, 10, 0, 0, 0, time.FixedZone("x", 3600))

func TestProductsOf_OneProductPerItemWithTheCustomerAndOffering(t *testing.T) {
	order := domain.OrderCompletedEvent{OrderID: "o1", SagaID: "s1", CustomerID: "c1",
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
	got, err := domain.ProductsOf(domain.OrderCompletedEvent{OrderID: "o1", Items: []byte(`[{"offeringId":"a"},{"offeringId":"b"}]`)}, now)

	require.NoError(t, err)
	assert.Equal(t, "0", got[0].OrderItemID)
	assert.Equal(t, "1", got[1].OrderItemID)
}

func TestProductsOf_NoItemsYieldNoProducts(t *testing.T) {
	for _, items := range []string{"", "[]", "null"} {
		got, err := domain.ProductsOf(domain.OrderCompletedEvent{OrderID: "o1", Items: []byte(items)}, now)
		require.NoError(t, err, items)
		assert.Empty(t, got, items)
	}
}

func TestProductsOf_ItemsThatAreNotAListAreInvalid(t *testing.T) {
	_, err := domain.ProductsOf(domain.OrderCompletedEvent{OrderID: "o1", Items: []byte(`{"not":"a list"}`)}, now)

	require.Error(t, err)
	assert.True(t, errors.Is(err, domain.ErrInvalidEvent))
}

func TestOrderCompletedEvent_Validate(t *testing.T) {
	assert.NoError(t, domain.OrderCompletedEvent{OrderID: "0b1c1a52-6a43-4b0c-9a35-9f1d8f2f5a10"}.Validate())
	err := domain.OrderCompletedEvent{OrderID: "nope"}.Validate()
	require.Error(t, err)
	assert.True(t, errors.Is(err, domain.ErrInvalidEvent))
}

func TestTerminationRequestedEvent_Terminations(t *testing.T) {
	a, b := uuid.NewString(), uuid.NewString()
	at := time.Date(2026, 12, 28, 10, 0, 0, 0, time.FixedZone("x", 3600))
	ev := domain.TerminationRequestedEvent{OrderID: uuid.NewString(), CustomerID: "c1", Date: at,
		Items: []byte(`[{"action":"delete","product":{"id":"` + a + `"}},{"action":"delete","product":{"id":"` + b + `"}}]`)}

	got, err := ev.Terminations()

	require.NoError(t, err)
	assert.Equal(t, []string{a, b}, got.ProductIDs)
	assert.Equal(t, "c1", got.CustomerID)
	assert.Equal(t, time.UTC, got.Date.Location())
	assert.True(t, got.Date.Equal(at))

	bad := func(mut func(*domain.TerminationRequestedEvent)) error {
		e := ev
		mut(&e)
		_, err := e.Terminations()
		return err
	}
	for name, mut := range map[string]func(*domain.TerminationRequestedEvent){
		"orderId not a UUID": func(e *domain.TerminationRequestedEvent) { e.OrderID = "x" },
		"no customer":        func(e *domain.TerminationRequestedEvent) { e.CustomerID = "" },
		"no date":            func(e *domain.TerminationRequestedEvent) { e.Date = time.Time{} },
		"items not a list":   func(e *domain.TerminationRequestedEvent) { e.Items = []byte(`{}`) },
		"no items":           func(e *domain.TerminationRequestedEvent) { e.Items = []byte(`[]`) },
		"an add": func(e *domain.TerminationRequestedEvent) {
			e.Items = []byte(`[{"action":"add","product":{"id":"` + a + `"}}]`)
		},
		"product not a UUID": func(e *domain.TerminationRequestedEvent) {
			e.Items = []byte(`[{"action":"delete","product":{"id":"x"}}]`)
		},
	} {
		assert.ErrorIs(t, bad(mut), domain.ErrInvalidEvent, name)
	}
}
