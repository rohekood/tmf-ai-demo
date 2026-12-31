package handler_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/credit-check/internal/adapter/handler"
)

type fakeEraser struct {
	ids []string
	err error
}

func (f *fakeEraser) EraseCustomer(_ context.Context, id string) error {
	f.ids = append(f.ids, id)
	return f.err
}

func TestHandleCustomerDeleted_ErasesTheCustomer(t *testing.T) {
	uc := &fakeEraser{}
	require.NoError(t, handler.NewErasureHandler(uc).HandleCustomerDeleted(context.Background(), []byte(`{"id":"c-1"}`)))
	assert.Equal(t, []string{"c-1"}, uc.ids)
}

// A malformed body can never succeed: dead-lettered at once (permanent), the erase never runs.
func TestHandleCustomerDeleted_MalformedBodyIsPermanent(t *testing.T) {
	for _, body := range []string{``, `[]`, `{"id":5}`, `{"id":"  "}`, `{}`, `not json`} {
		uc := &fakeEraser{}
		err := handler.NewErasureHandler(uc).HandleCustomerDeleted(context.Background(), []byte(body))
		require.Error(t, err, body)
		assert.True(t, rabbitmq.IsPermanent(err), body)
		assert.Empty(t, uc.ids, body)
	}
}

// A database or broker failure is retried, never acknowledged.
func TestHandleCustomerDeleted_ARuntimeFailureIsRetried(t *testing.T) {
	boom := errors.New("db down")
	err := handler.NewErasureHandler(&fakeEraser{err: boom}).HandleCustomerDeleted(context.Background(), []byte(`{"id":"c-1"}`))
	require.ErrorIs(t, err, boom)
	assert.False(t, rabbitmq.IsPermanent(err))
}

type erasureConsumer struct {
	rabbitmq.Consumer
	keys []string
	err  error
}

func (r *erasureConsumer) Subscribe(key string, _ rabbitmq.ConsumerHandler) error {
	r.keys = append(r.keys, key)
	return r.err
}

func TestErasureHandler_Bind(t *testing.T) {
	c := &erasureConsumer{}
	require.NoError(t, handler.NewErasureHandler(&fakeEraser{}).Bind(c))
	assert.Equal(t, []string{"evt.customer.deleted"}, c.keys)

	c = &erasureConsumer{err: errors.New("no")}
	err := handler.NewErasureHandler(&fakeEraser{}).Bind(c)
	require.ErrorContains(t, err, "failed to bind evt.customer.deleted")
}
