package handler_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/order-decomposition/internal/adapter/handler"
	"tmf/services/order-decomposition/internal/core/domain"
)

type fakeUC struct {
	got       domain.OrderCompletedEvent
	err       error
	terminate []domain.OrderCompletedEvent
}

func (f *fakeUC) TerminationRequested(_ context.Context, e domain.OrderCompletedEvent) error {
	f.terminate = append(f.terminate, e)
	return f.err
}

func (f *fakeUC) OrderCompleted(_ context.Context, e domain.OrderCompletedEvent) error {
	f.got = e
	return f.err
}

func TestHandleOrderCompleted_PassesTheEventToTheUseCase(t *testing.T) {
	uc := &fakeUC{}

	err := handler.NewEventHandler(uc).HandleOrderCompleted(context.Background(),
		[]byte(`{"sagaId":"s","orderId":"o","customerId":"c","items":[{"id":"1"}]}`))

	require.NoError(t, err)
	assert.Equal(t, "s", uc.got.SagaID)
	assert.Equal(t, "o", uc.got.OrderID)
	assert.Equal(t, "c", uc.got.CustomerID)
	assert.JSONEq(t, `[{"id":"1"}]`, string(uc.got.Items))
}

func TestHandleOrderCompleted_FailureClasses(t *testing.T) {
	t.Run("not JSON is permanent", func(t *testing.T) {
		err := handler.NewEventHandler(&fakeUC{}).HandleOrderCompleted(context.Background(), []byte(`{`))
		assert.True(t, rabbitmq.IsPermanent(err))
	})
	t.Run("an invalid event is permanent", func(t *testing.T) {
		err := handler.NewEventHandler(&fakeUC{err: domain.ErrInvalidEvent}).HandleOrderCompleted(context.Background(), []byte(`{}`))
		assert.True(t, rabbitmq.IsPermanent(err))
	})
	t.Run("any other failure is retried", func(t *testing.T) {
		boom := errors.New("db down")
		err := handler.NewEventHandler(&fakeUC{err: boom}).HandleOrderCompleted(context.Background(), []byte(`{}`))
		assert.ErrorIs(t, err, boom)
		assert.False(t, rabbitmq.IsPermanent(err))
	})
}

func TestHandleTerminationRequested_PassesTheEventToTheTerminationUseCase(t *testing.T) {
	uc := &fakeUC{}

	err := handler.NewEventHandler(uc).HandleTerminationRequested(context.Background(),
		[]byte(`{"sagaId":"s","orderId":"o","customerId":"c","items":[{"id":"1","action":"delete"}]}`))

	require.NoError(t, err)
	require.Len(t, uc.terminate, 1)
	assert.Equal(t, "o", uc.terminate[0].OrderID)
	assert.JSONEq(t, `[{"id":"1","action":"delete"}]`, string(uc.terminate[0].Items))
	assert.Empty(t, uc.got.OrderID, "the completed path was not taken")
}

func TestHandleTerminationRequested_FailureClasses(t *testing.T) {
	h := func(err error) *handler.EventHandler { return handler.NewEventHandler(&fakeUC{err: err}) }
	assert.True(t, rabbitmq.IsPermanent(h(nil).HandleTerminationRequested(context.Background(), []byte(`{`))))
	assert.True(t, rabbitmq.IsPermanent(h(domain.ErrInvalidEvent).HandleTerminationRequested(context.Background(), []byte(`{}`))))
	boom := errors.New("db down")
	err := h(boom).HandleTerminationRequested(context.Background(), []byte(`{}`))
	assert.ErrorIs(t, err, boom)
	assert.False(t, rabbitmq.IsPermanent(err))
}
