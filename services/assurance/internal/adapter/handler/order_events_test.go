package handler_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/assurance/internal/adapter/handler"
	"tmf/services/assurance/internal/core/domain"
)

const orderUUID = "0b6c3e0e-3f7a-4c0a-9a0e-6d0f6f0a1b2c"

// fakeOrderSLA records the calls and answers err.
type fakeOrderSLA struct {
	placed domain.PlacedOrder
	ended  []string
	err    error
	starts int
}

func (f *fakeOrderSLA) StartOrderClock(_ context.Context, o domain.PlacedOrder) (bool, error) {
	f.starts++
	f.placed = o
	return f.err == nil, f.err
}

func (f *fakeOrderSLA) EndOrderClock(_ context.Context, orderID, status string) (bool, error) {
	f.ended = append(f.ended, orderID+" "+status)
	return f.err == nil, f.err
}

func TestOrderEvents_CreatedStartsTheClock(t *testing.T) {
	svc := &fakeOrderSLA{}
	require.NoError(t, handler.NewOrderEvents(svc).HandleOrderCreated(context.Background(),
		[]byte(`{"sagaId":"saga-1","orderId":"`+orderUUID+`","customerId":"org-1"}`)))
	assert.Equal(t, domain.PlacedOrder{OrderID: orderUUID, SagaID: "saga-1", CustomerID: "org-1"}, svc.placed)
}

func TestOrderEvents_ReviewedStartsTheClockOfAnApprovedHeldOrderOnly(t *testing.T) {
	ctx := context.Background()
	svc := &fakeOrderSLA{}
	e := handler.NewOrderEvents(svc)
	reviewed := func(decision, result string) []byte {
		return []byte(`{"sagaId":"saga-1","orderId":"` + orderUUID + `","customerId":"org-1","decision":"` + decision + `","result":"` + result + `"}`)
	}
	for _, c := range [][2]string{{"rejected", "applied"}, {"rejected", "already_applied"}, {"approved", "conflict"}, {"approved", ""}, {"", "applied"}} {
		require.NoError(t, e.HandleOrderReviewed(ctx, reviewed(c[0], c[1])), c)
	}
	assert.Zero(t, svc.starts, "a rejection and a conflict start nothing")

	for _, result := range []string{"applied", "already_applied"} {
		require.NoError(t, e.HandleOrderReviewed(ctx, reviewed("approved", result)), result)
	}
	assert.Equal(t, 2, svc.starts)
	assert.Equal(t, domain.PlacedOrder{OrderID: orderUUID, SagaID: "saga-1", CustomerID: "org-1"}, svc.placed)
}

func TestOrderEvents_FulfilmentChangedEndsTheClockOnCompletedOrCancelledOnly(t *testing.T) {
	svc := &fakeOrderSLA{}
	e := handler.NewOrderEvents(svc)
	for _, state := range []string{"acknowledged", "inProgress", "failed", ""} {
		require.NoError(t, e.HandleFulfilmentChanged(context.Background(), []byte(`{"orderId":"`+orderUUID+`","fulfilmentState":"`+state+`"}`)), state)
	}
	assert.Empty(t, svc.ended, "a failed service order is fallout: the order is still unfulfilled")

	require.NoError(t, e.HandleFulfilmentChanged(context.Background(), []byte(`{"orderId":"`+orderUUID+`","fulfilmentState":"completed"}`)))
	require.NoError(t, e.HandleFulfilmentChanged(context.Background(), []byte(`{"orderId":"`+orderUUID+`","fulfilmentState":"cancelled"}`)))
	assert.Equal(t, []string{orderUUID + " fulfilled", orderUUID + " cancelled"}, svc.ended)
}

func TestOrderEvents_CancelledEndsTheClockOnACancelResultOnly(t *testing.T) {
	svc := &fakeOrderSLA{}
	e := handler.NewOrderEvents(svc)
	for _, result := range []string{"not_found", "", "refused"} {
		require.NoError(t, e.HandleOrderCancelled(context.Background(), []byte(`{"orderId":"`+orderUUID+`","result":"`+result+`"}`)), result)
	}
	assert.Empty(t, svc.ended)
	for _, result := range []string{"cancelled", "already_cancelled"} {
		require.NoError(t, e.HandleOrderCancelled(context.Background(), []byte(`{"orderId":"`+orderUUID+`","result":"`+result+`"}`)), result)
	}
	assert.Equal(t, []string{orderUUID + " cancelled", orderUUID + " cancelled"}, svc.ended)
}

func TestOrderEvents_WhatCanNeverBeProcessedIsDeadLettered(t *testing.T) {
	ctx := context.Background()
	e := handler.NewOrderEvents(&fakeOrderSLA{})
	for name, err := range map[string]error{
		"created: not json":    e.HandleOrderCreated(ctx, []byte(`{`)),
		"reviewed: not json":   e.HandleOrderReviewed(ctx, []byte(`{`)),
		"fulfilment: not json": e.HandleFulfilmentChanged(ctx, []byte(`{`)),
		"cancelled: not json":  e.HandleOrderCancelled(ctx, []byte(`{`)),
	} {
		require.Error(t, err, name)
		assert.True(t, rabbitmq.IsPermanent(err), name)
	}
	for name, cause := range map[string]error{"invalid": domain.ErrInvalidRequest, "unclassified": domain.ErrUnclassifiedCustomer} {
		e := handler.NewOrderEvents(&fakeOrderSLA{err: cause})
		for hname, err := range map[string]error{
			"created":    e.HandleOrderCreated(ctx, []byte(`{"orderId":"x"}`)),
			"reviewed":   e.HandleOrderReviewed(ctx, []byte(`{"orderId":"x","decision":"approved","result":"applied"}`)),
			"fulfilment": e.HandleFulfilmentChanged(ctx, []byte(`{"orderId":"x","fulfilmentState":"completed"}`)),
			"cancelled":  e.HandleOrderCancelled(ctx, []byte(`{"orderId":"x","result":"cancelled"}`)),
		} {
			assert.True(t, rabbitmq.IsPermanent(err), name+" "+hname)
		}
	}
}

func TestOrderEvents_AnyOtherFailureIsRetried(t *testing.T) {
	ctx := context.Background()
	e := handler.NewOrderEvents(&fakeOrderSLA{err: errBoom})
	for name, err := range map[string]error{
		"created":    e.HandleOrderCreated(ctx, []byte(`{"orderId":"x"}`)),
		"reviewed":   e.HandleOrderReviewed(ctx, []byte(`{"orderId":"x","decision":"approved","result":"applied"}`)),
		"fulfilment": e.HandleFulfilmentChanged(ctx, []byte(`{"orderId":"x","fulfilmentState":"completed"}`)),
		"cancelled":  e.HandleOrderCancelled(ctx, []byte(`{"orderId":"x","result":"cancelled"}`)),
	} {
		assert.ErrorIs(t, err, errBoom, name)
		assert.False(t, rabbitmq.IsPermanent(err), name)
	}
}
