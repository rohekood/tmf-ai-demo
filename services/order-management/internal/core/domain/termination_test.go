package domain

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTerminationRequest_Validate(t *testing.T) {
	a, b := uuid.NewString(), uuid.NewString()
	assert.NoError(t, TerminationRequest{ProductIDs: []string{a, b}}.Validate())
	tooMany := make([]string, maxTerminationItems+1)
	for i := range tooMany {
		tooMany[i] = uuid.NewString()
	}
	for name, ids := range map[string][]string{"none": nil, "too many": tooMany, "not a uuid": {"nope"}, "twice": {a, a}} {
		assert.ErrorIs(t, TerminationRequest{ProductIDs: ids}.Validate(), ErrInvalidRequest, name)
	}
}

func TestTerminable(t *testing.T) {
	mine := OwnedProduct{ID: "p1", CustomerID: "c1", Status: "created"}
	other := OwnedProduct{ID: "p2", CustomerID: "c2", Status: "created"}
	nobody := OwnedProduct{ID: "p3"}
	ended := OwnedProduct{ID: "p4", CustomerID: "c1", Status: StatusTerminated}

	got, err := TerminationRequest{OwnerID: "c1", Note: "moving"}.Terminable([]OwnedProduct{mine})
	require.NoError(t, err)
	assert.Equal(t, "c1", got.CustomerID)
	assert.Equal(t, "moving", got.Note)

	got, err = TerminationRequest{}.Terminable([]OwnedProduct{other})
	require.NoError(t, err, "an operator reaches any customer's product")
	assert.Equal(t, "c2", got.CustomerID)

	_, err = TerminationRequest{OwnerID: "c1"}.Terminable([]OwnedProduct{other})
	assert.ErrorIs(t, err, ErrProductNotFound)
	_, err = TerminationRequest{OwnerID: "c1"}.Terminable([]OwnedProduct{mine, other})
	assert.ErrorIs(t, err, ErrProductNotFound)
	_, err = TerminationRequest{}.Terminable([]OwnedProduct{nobody})
	assert.ErrorIs(t, err, ErrProductNotFound, "a product with no owner is nobody's")
	_, err = TerminationRequest{}.Terminable([]OwnedProduct{mine, other})
	assert.ErrorIs(t, err, ErrInvalidRequest, "one customer per order")
	_, err = TerminationRequest{OwnerID: "c1"}.Terminable([]OwnedProduct{mine, ended})
	assert.ErrorIs(t, err, ErrNotTerminable)
}

func TestCheckOriginal(t *testing.T) {
	p := OwnedProduct{ID: "p", OrderID: "o"}
	fulfil := func(state string) *Fulfilment { return &Fulfilment{State: state} }
	cases := []struct {
		name  string
		order ProductOrder
		known bool
		ok    bool
	}{
		{"unknown order", ProductOrder{}, false, false},
		{"a termination is not a sale", ProductOrder{Kind: KindTermination, State: StateCompleted}, true, false},
		{"cancelled order", ProductOrder{State: StateCancelled}, true, true},
		{"held order", ProductOrder{State: StateHeld}, true, false},
		{"no fulfilment yet", ProductOrder{State: StateCompleted}, true, false},
		{"fulfilment in progress", ProductOrder{State: StateCompleted, Fulfilment: fulfil(FulfilmentInProgress)}, true, false},
		{"fulfilment acknowledged", ProductOrder{State: StateCompleted, Fulfilment: fulfil(FulfilmentAcknowledged)}, true, false},
		{"fulfilment completed", ProductOrder{State: StateCompleted, Fulfilment: fulfil(FulfilmentCompleted)}, true, true},
		{"fulfilment failed", ProductOrder{State: StateCompleted, Fulfilment: fulfil(FulfilmentFailed)}, true, true},
		{"fulfilment cancelled", ProductOrder{State: StateCompleted, Fulfilment: fulfil(FulfilmentCancelled)}, true, true},
		{"nothing to fulfil, acknowledged", ProductOrder{State: StateCompleted, Fulfilment: &Fulfilment{State: FulfilmentAcknowledged, NothingToFulfil: true}}, true, true},
		{"nothing to fulfil, completed", ProductOrder{State: StateCompleted, Fulfilment: &Fulfilment{State: FulfilmentCompleted, NothingToFulfil: true}}, true, true},
		{"nothing to fulfil does not accept a held order", ProductOrder{State: StateHeld, Fulfilment: &Fulfilment{State: FulfilmentAcknowledged, NothingToFulfil: true}}, true, false},
	}
	for _, tc := range cases {
		err := CheckOriginal(tc.order, tc.known, p)
		if tc.ok {
			assert.NoError(t, err, tc.name)
		} else {
			assert.ErrorIs(t, err, ErrNotTerminable, tc.name)
		}
	}
}

func TestNewTerminationOrder(t *testing.T) {
	now := time.Date(2026, 12, 28, 9, 0, 0, 123456789, time.UTC)
	t1 := Termination{CustomerID: "c1", Note: "n", Products: []OwnedProduct{
		{ID: "p1", OfferingID: "off", OrderID: "o1", OrderItemID: "i1"}, {ID: "p2", OrderID: "o1", OrderItemID: "i2"}}}
	o := NewTerminationOrder(t1, now)

	assert.Equal(t, KindTermination, o.Kind)
	assert.Equal(t, StateCompleted, o.State)
	assert.Equal(t, "c1", o.CustomerID)
	assert.NotEqual(t, o.ID, o.SagaID)
	_, err := uuid.Parse(o.SagaID)
	require.NoError(t, err)
	assert.Equal(t, []string{"p1", "p2"}, TerminationIDs(o))
	assert.Contains(t, string(o.Cart), `"action":"delete"`)
	assert.Contains(t, string(o.Cart), `"note":"n"`)
	assert.True(t, strings.Contains(string(o.Cart), `"terminationDate":"2026-12-28T09:00:00.123456Z"`), string(o.Cart))

	assert.NotContains(t, string(NewTerminationOrder(Termination{Products: t1.Products}, now).Cart), "note")
}

func TestRequestCancel_ATerminationOrderCannotBeCancelled(t *testing.T) {
	_, err := RequestCancel(ProductOrder{Kind: KindTermination, State: StateCompleted})
	assert.ErrorIs(t, err, ErrNotCancellable)
}

func TestOrderFilter_ValidatesKindAndFulfilment(t *testing.T) {
	assert.True(t, OrderFilter{}.Valid())
	assert.True(t, OrderFilter{Kind: KindTermination, Fulfilment: FulfilmentOpen}.Valid())
	assert.True(t, OrderFilter{Kind: KindPurchase, Fulfilment: FulfilmentFailed}.Valid())
	assert.False(t, OrderFilter{Kind: "refund"}.Valid())
	assert.False(t, OrderFilter{Fulfilment: "stuck"}.Valid())
}

func TestTerminationFailed_OnlyATerminationWhoseServiceOrderFailed(t *testing.T) {
	failed := &Fulfilment{State: FulfilmentFailed}
	assert.True(t, ProductOrder{Kind: KindTermination, Fulfilment: failed}.TerminationFailed())
	assert.False(t, ProductOrder{Kind: KindPurchase, Fulfilment: failed}.TerminationFailed())
	assert.False(t, ProductOrder{Kind: KindTermination}.TerminationFailed())
	assert.False(t, ProductOrder{Kind: KindTermination, Fulfilment: &Fulfilment{State: FulfilmentCompleted}}.TerminationFailed())
}
