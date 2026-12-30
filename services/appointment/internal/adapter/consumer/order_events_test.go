package consumer_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/appointment/internal/adapter/consumer"
	"tmf/services/appointment/internal/core/domain"
)

type fakeCancellation struct {
	orders []string
	err    error
}

func (f *fakeCancellation) CancelForOrder(_ context.Context, orderID string) error {
	f.orders = append(f.orders, orderID)
	if orderID == "" {
		return domain.Invalid("orderId is required")
	}
	return f.err
}

func TestHandleOrderCancelled_CancelledAndAlreadyCancelledReleaseTheAppointments(t *testing.T) {
	svc := &fakeCancellation{}
	e := consumer.NewOrderEvents(svc)
	require.NoError(t, e.HandleOrderCancelled(context.Background(), []byte(`{"orderId":"o1","result":"cancelled","sagaId":"s","customerId":"c"}`)))
	require.NoError(t, e.HandleOrderCancelled(context.Background(), []byte(`{"orderId":"o1","result":"already_cancelled"}`)))
	assert.Equal(t, []string{"o1", "o1"}, svc.orders)
}

func TestHandleOrderCancelled_NotFoundAndUnknownResultsChangeNothing(t *testing.T) {
	svc := &fakeCancellation{}
	e := consumer.NewOrderEvents(svc)
	require.NoError(t, e.HandleOrderCancelled(context.Background(), []byte(`{"orderId":"o1","result":"not_found"}`)))
	require.NoError(t, e.HandleOrderCancelled(context.Background(), []byte(`{"orderId":"o1"}`)))
	assert.Empty(t, svc.orders)
}

func TestHandleOrderCancelled_UnprocessableIsDeadLetteredAndOtherFailuresAreRetried(t *testing.T) {
	svc := &fakeCancellation{}
	e := consumer.NewOrderEvents(svc)
	err := e.HandleOrderCancelled(context.Background(), []byte(`not json`))
	assert.True(t, rabbitmq.IsPermanent(err), "not JSON is dead-lettered")
	err = e.HandleOrderCancelled(context.Background(), []byte(`{"result":"cancelled"}`))
	assert.True(t, rabbitmq.IsPermanent(err), "cancelled without an order is dead-lettered")

	boom := errors.New("boom")
	svc.err = boom
	err = e.HandleOrderCancelled(context.Background(), []byte(`{"orderId":"o1","result":"cancelled"}`))
	require.ErrorIs(t, err, boom)
	assert.False(t, rabbitmq.IsPermanent(err), "a transient failure is retried")
}
