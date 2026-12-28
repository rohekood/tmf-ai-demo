package domain_test

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-inventory/internal/core/domain"
)

var now = time.Date(2026, 12, 1, 10, 0, 0, 0, time.FixedZone("x", 3600))

func TestValidState(t *testing.T) {
	for _, s := range []string{"feasibilityChecked", "designed", "reserved", "inactive", "active", "terminated"} {
		assert.True(t, domain.ValidState(s), s)
	}
	for _, s := range []string{"", "Active", "completed", "cancelled"} {
		assert.False(t, domain.ValidState(s), s)
	}
}

func TestCompleted_OnlyTheCompletedState(t *testing.T) {
	assert.True(t, domain.ServiceOrderEvent{State: "completed"}.Completed())
	for _, s := range []string{"", "acknowledged", "inProgress", "failed", "cancelled"} {
		assert.False(t, domain.ServiceOrderEvent{State: s}.Completed(), s)
	}
}

func TestValidate_TheServiceOrderIDMustBeAUUID(t *testing.T) {
	require.NoError(t, domain.ServiceOrderEvent{ServiceOrderID: uuid.NewString()}.Validate())
	err := domain.ServiceOrderEvent{ServiceOrderID: "so-1"}.Validate()
	require.Error(t, err)
	assert.True(t, errors.Is(err, domain.ErrInvalidEvent))
}

func TestServicesOf_OneActiveServicePerAddItem(t *testing.T) {
	evt := domain.ServiceOrderEvent{
		ServiceOrderID: uuid.NewString(), ProductOrderID: "po-1", SagaID: "saga-1", CustomerID: "cust-1",
		State: "completed",
		Items: []domain.ServiceOrderItem{
			{ID: "1", Action: "add", SpecificationID: "CFS_HSI"},
			{ID: "2", Action: "add", SpecificationID: "RFS_GPON"},
			{ID: "3", Action: "delete", SpecificationID: "RFS_GPON"},
		},
	}

	got, err := domain.ServicesOf(evt, now)

	require.NoError(t, err)
	require.Len(t, got, 2, "a non-add item creates no service")
	assert.NotEqual(t, got[0].ID, got[1].ID)
	_, err = uuid.Parse(got[0].ID)
	assert.NoError(t, err)
	assert.Equal(t, domain.Service{
		ID: got[0].ID, ServiceOrderID: evt.ServiceOrderID, ServiceOrderItemID: "1", ProductOrderID: "po-1",
		SagaID: "saga-1", CustomerID: "cust-1", SpecificationID: "CFS_HSI", State: domain.StateActive,
		CreatedAt: now.UTC(),
	}, got[0])
	assert.Equal(t, "2", got[1].ServiceOrderItemID)
	assert.Equal(t, time.UTC, got[0].CreatedAt.Location())
}

func TestServicesOf_NoItemsNoServices(t *testing.T) {
	got, err := domain.ServicesOf(domain.ServiceOrderEvent{ServiceOrderID: uuid.NewString()}, now)
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestServicesOf_AnItemWithoutAnIDIsInvalid(t *testing.T) {
	_, err := domain.ServicesOf(domain.ServiceOrderEvent{
		ServiceOrderID: uuid.NewString(),
		Items:          []domain.ServiceOrderItem{{ID: "1", Action: "add"}, {Action: "add"}},
	}, now)
	require.Error(t, err)
	assert.True(t, errors.Is(err, domain.ErrInvalidEvent))
}

func TestProductOrderCancelledEvent_OnlyACancelledOrderTerminates(t *testing.T) {
	for result, want := range map[string]bool{"cancelled": true, "already_cancelled": true, "not_found": false, "": false, "Cancelled": false} {
		assert.Equal(t, want, domain.ProductOrderCancelledEvent{OrderID: "po", Result: result}.Cancelled(), result)
	}
}

func TestProductOrderCancelledEvent_Validate(t *testing.T) {
	assert.NoError(t, domain.ProductOrderCancelledEvent{OrderID: "po"}.Validate())
	err := domain.ProductOrderCancelledEvent{}.Validate()
	require.Error(t, err)
	assert.True(t, errors.Is(err, domain.ErrInvalidEvent))
}

func TestTerminationsOf_OneTargetPerDeleteItem(t *testing.T) {
	evt := domain.ServiceOrderEvent{ServiceOrderID: uuid.NewString(), Items: []domain.ServiceOrderItem{
		{ID: "1", Action: "add", SpecificationID: "CFS_HSI"},
		{ID: "2", Action: "delete", Terminates: &domain.Target{ProductOrderID: "po-1", ServiceOrderItemID: "i1.1"}},
		{ID: "3", Action: "delete", Terminates: &domain.Target{ProductOrderID: "po-1", ServiceOrderItemID: "i1.2"}},
	}}

	got, err := domain.TerminationsOf(evt)

	require.NoError(t, err)
	assert.Equal(t, []domain.Target{{ProductOrderID: "po-1", ServiceOrderItemID: "i1.1"}, {ProductOrderID: "po-1", ServiceOrderItemID: "i1.2"}}, got)
	none, err := domain.TerminationsOf(domain.ServiceOrderEvent{})
	require.NoError(t, err)
	assert.Empty(t, none)
}

func TestTerminationsOf_ADeleteItemThatNamesNothingIsInvalid(t *testing.T) {
	for name, target := range map[string]*domain.Target{
		"no target":        nil,
		"no product order": {ServiceOrderItemID: "i1"},
		"no item":          {ProductOrderID: "po"},
	} {
		_, err := domain.TerminationsOf(domain.ServiceOrderEvent{ServiceOrderID: "so", Items: []domain.ServiceOrderItem{{ID: "1", Action: "delete", Terminates: target}}})
		assert.True(t, errors.Is(err, domain.ErrInvalidEvent), name)
	}
}
