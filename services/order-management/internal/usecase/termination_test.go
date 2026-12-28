package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/order-management/internal/core/domain"
)

type fakeDirectory struct {
	products map[string]domain.OwnedProduct
	err      error
}

func (f fakeDirectory) Product(_ context.Context, id string) (domain.OwnedProduct, error) {
	if f.err != nil {
		return domain.OwnedProduct{}, f.err
	}
	p, ok := f.products[id]
	if !ok {
		return domain.OwnedProduct{}, domain.ErrProductNotFound
	}
	return p, nil
}

func product(customer string) domain.OwnedProduct {
	return domain.OwnedProduct{
		ID: uuid.NewString(), CustomerID: customer, OfferingID: "off-1", Status: "created",
		OrderID: uuid.NewString(), OrderItemID: "item-1",
	}
}

func TestTerminateProducts_StoresTheOrderAndQueuesTheEvent(t *testing.T) {
	p := product("cust-1")
	repo := &fakeRepo{}
	uc := NewOrderUseCase(repo, WithProductDirectory(fakeDirectory{products: map[string]domain.OwnedProduct{p.ID: p}}))
	uc.(*orderUseCase).now = func() time.Time { return time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC) }

	order, err := uc.TerminateProducts(context.Background(), domain.TerminationRequest{OwnerID: "cust-1", ProductIDs: []string{p.ID}})

	require.NoError(t, err)
	assert.Equal(t, domain.KindTermination, order.Kind)
	assert.Equal(t, domain.StateCompleted, order.State)
	assert.Equal(t, "cust-1", order.CustomerID)
	require.Len(t, repo.terminated, 1)
	assert.Equal(t, []domain.OwnedProduct{p}, repo.terminatedItems[0])
	evt := repo.terminateEvents[0]
	assert.Equal(t, rabbitmq.EvtOrderManagementTerminationRequested, evt.Topic)
	var body struct {
		OrderID, CustomerID, SagaID string
		TerminationDate             time.Time
		Items                       []map[string]any
	}
	require.NoError(t, json.Unmarshal(evt.Payload, &body))
	assert.Equal(t, order.ID, body.OrderID)
	assert.Equal(t, order.SagaID, body.SagaID)
	assert.Equal(t, "cust-1", body.CustomerID)
	assert.True(t, body.TerminationDate.Equal(time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)))
	require.Len(t, body.Items, 1)
	assert.Equal(t, "delete", body.Items[0]["action"])
	assert.Equal(t, p.OrderID, body.Items[0]["originalOrderId"])
	assert.Equal(t, "item-1", body.Items[0]["originalItemId"])
	assert.Equal(t, "off-1", body.Items[0]["offeringId"])
	assert.Equal(t, map[string]any{"id": p.ID}, body.Items[0]["product"])
}

func TestTerminateProducts_Refusals(t *testing.T) {
	mine, foreign, ended := product("cust-1"), product("cust-2"), product("cust-1")
	ended.Status = domain.StatusTerminated
	dir := fakeDirectory{products: map[string]domain.OwnedProduct{mine.ID: mine, foreign.ID: foreign, ended.ID: ended}}
	boom := errors.New("db down")
	cases := []struct {
		name string
		req  domain.TerminationRequest
		want error
	}{
		{"no directory", domain.TerminationRequest{ProductIDs: []string{mine.ID}}, domain.ErrTerminationUnavailable},
		{"invalid", domain.TerminationRequest{}, domain.ErrInvalidRequest},
		{"unknown product", domain.TerminationRequest{OwnerID: "cust-1", ProductIDs: []string{uuid.NewString()}}, domain.ErrProductNotFound},
		{"another customer's product", domain.TerminationRequest{OwnerID: "cust-1", ProductIDs: []string{foreign.ID}}, domain.ErrProductNotFound},
		{"terminated already", domain.TerminationRequest{OwnerID: "cust-1", ProductIDs: []string{ended.ID}}, domain.ErrNotTerminable},
		{"directory down", domain.TerminationRequest{ProductIDs: []string{mine.ID}}, domain.ErrProductInventoryUnavailable},
		{"store fails", domain.TerminationRequest{OwnerID: "cust-1", ProductIDs: []string{mine.ID}}, boom},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := &fakeRepo{}
			var uc = NewOrderUseCase(repo, WithProductDirectory(dir))
			switch tc.name {
			case "no directory":
				uc = NewOrderUseCase(repo)
			case "directory down":
				uc = NewOrderUseCase(repo, WithProductDirectory(fakeDirectory{err: domain.ErrProductInventoryUnavailable}))
			case "store fails":
				repo.terminateErr = boom
			}
			_, err := uc.TerminateProducts(context.Background(), tc.req)
			assert.ErrorIs(t, err, tc.want)
			if tc.want != boom {
				assert.Empty(t, repo.terminated, "nothing is stored")
			}
		})
	}
}
