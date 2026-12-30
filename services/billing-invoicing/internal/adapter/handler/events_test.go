package handler_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/billing-invoicing/internal/adapter/handler"
	"tmf/services/billing-invoicing/internal/core/domain"
)

func TestHandleTerminationRequested_PassesTheEventToTheUseCase(t *testing.T) {
	svc := &fakeSvc{}
	payload := `{"sagaId":"s","orderId":"term-1","customerId":"c1","terminationDate":"2026-12-28T10:00:00Z",
		"items":[{"id":"1","action":"delete","originalOrderId":"po-1","originalItemId":"i1"}]}`

	require.NoError(t, handler.NewEvents(svc).HandleTerminationRequested(context.Background(), []byte(payload)))

	assert.Equal(t, "term-1", svc.gotEvent.OrderID)
	assert.Equal(t, "c1", svc.gotEvent.CustomerID)
	assert.True(t, svc.gotEvent.Date.Equal(time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)))
	assert.JSONEq(t, `[{"id":"1","action":"delete","originalOrderId":"po-1","originalItemId":"i1"}]`, string(svc.gotEvent.Items))
}

func TestHandleTerminationRequested_FailureClasses(t *testing.T) {
	ctx := context.Background()
	assert.True(t, rabbitmq.IsPermanent(handler.NewEvents(&fakeSvc{}).HandleTerminationRequested(ctx, []byte("{"))), "not JSON is dead-lettered")
	assert.True(t, rabbitmq.IsPermanent(handler.NewEvents(&fakeSvc{err: domain.ErrInvalidEvent}).HandleTerminationRequested(ctx, []byte("{}"))))
	boom := errors.New("db down")
	err := handler.NewEvents(&fakeSvc{err: boom}).HandleTerminationRequested(ctx, []byte("{}"))
	assert.ErrorIs(t, err, boom)
	assert.False(t, rabbitmq.IsPermanent(err), "any other failure is retried")
}

func TestHandleOrderCompleted_RecordsTheSagaOfTheOrder(t *testing.T) {
	svc := &fakeSvc{}

	require.NoError(t, handler.NewEvents(svc).HandleOrderCompleted(context.Background(),
		[]byte(`{"sagaId":"s1","orderId":"o1","customerId":"c1","cartId":"x","items":[{"id":"i1"}]}`)))

	assert.Equal(t, domain.OrderCompletedEvent{SagaID: "s1", OrderID: "o1", CustomerID: "c1"}, svc.gotOrder)
}

func TestHandleOrderCompleted_FailureClasses(t *testing.T) {
	ctx := context.Background()
	assert.True(t, rabbitmq.IsPermanent(handler.NewEvents(&fakeSvc{}).HandleOrderCompleted(ctx, []byte("{"))), "not JSON is dead-lettered")
	assert.True(t, rabbitmq.IsPermanent(handler.NewEvents(&fakeSvc{err: domain.ErrInvalidEvent}).HandleOrderCompleted(ctx, []byte("{}"))))
	boom := errors.New("db down")
	err := handler.NewEvents(&fakeSvc{err: boom}).HandleOrderCompleted(ctx, []byte("{}"))
	assert.ErrorIs(t, err, boom)
	assert.False(t, rabbitmq.IsPermanent(err), "any other failure is retried")
}

func TestHandlePaymentRefunded_ReconcilesTheCustomersPayments(t *testing.T) {
	// The body is Account Payment's evt.payment.refunded: only the customer is read.
	payload := `{"paymentId":"p1","billingAccountId":"7d1f6c0a-0000-4000-8000-000000000001","customerId":"c1","billId":"b1",
		"result":"refunded","amount":{"value":"12.50","currency":"EUR"},"reference":"rf-1"}`
	svc := &fakeSvc{}
	ev := handler.NewEvents(svc)

	require.NoError(t, ev.HandlePaymentRefunded(context.Background(), []byte(payload)))
	assert.Equal(t, "c1", svc.gotAcct, "Billing names the account by the customer id, not Account Payment's account id")
	assert.Equal(t, 1, svc.calls)

	// A redelivery asks again: the use case is the idempotent part.
	require.NoError(t, ev.HandlePaymentRefunded(context.Background(), []byte(payload)))
	assert.Equal(t, 2, svc.calls)
}

func TestHandlePaymentRefunded_FailureClasses(t *testing.T) {
	ctx := context.Background()
	assert.True(t, rabbitmq.IsPermanent(handler.NewEvents(&fakeSvc{}).HandlePaymentRefunded(ctx, []byte("{"))), "not JSON is dead-lettered")
	assert.True(t, rabbitmq.IsPermanent(handler.NewEvents(&fakeSvc{err: domain.ErrInvalidRequest}).HandlePaymentRefunded(ctx, []byte(`{"paymentId":"p"}`))),
		"no usable customer can never be processed")
	for _, err := range []error{errors.New("db down"), domain.ErrPaymentsUnavailable} {
		got := handler.NewEvents(&fakeSvc{err: err}).HandlePaymentRefunded(ctx, []byte(`{"customerId":"c1"}`))
		assert.ErrorIs(t, got, err)
		assert.False(t, rabbitmq.IsPermanent(got), "%v is retried", err)
	}
}
