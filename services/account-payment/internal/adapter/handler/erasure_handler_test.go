package handler

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
)

type fakeEraser struct {
	ids []string
	err error
}

func (f *fakeEraser) EraseCustomer(_ context.Context, id string) error {
	f.ids = append(f.ids, id)
	return f.err
}

func TestHandleCustomerDeletedErasesTheCustomer(t *testing.T) {
	e := &fakeEraser{}
	require.NoError(t, NewErasureHandler(e).HandleCustomerDeleted(context.Background(), []byte(`{"id":"cust-1"}`)))
	assert.Equal(t, []string{"cust-1"}, e.ids)
}

// A malformed body can never succeed: dead-lettered at once (permanent), the erase never runs.
func TestHandleCustomerDeletedMalformedBodyIsPermanent(t *testing.T) {
	for _, body := range []string{``, `[]`, `{"id":5}`, `{"id":"  "}`, `{}`, `not json`} {
		e := &fakeEraser{}
		err := NewErasureHandler(e).HandleCustomerDeleted(context.Background(), []byte(body))
		require.Error(t, err, body)
		assert.True(t, rabbitmq.IsPermanent(err), body)
		assert.Empty(t, e.ids, body)
	}
}

// A database failure is retried, never acknowledged.
func TestHandleCustomerDeletedARuntimeFailureIsRetried(t *testing.T) {
	boom := errors.New("db down")
	err := NewErasureHandler(&fakeEraser{err: boom}).HandleCustomerDeleted(context.Background(), []byte(`{"id":"cust-1"}`))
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

func TestErasureHandlerBind(t *testing.T) {
	c := &erasureConsumer{}
	require.NoError(t, NewErasureHandler(&fakeEraser{}).Bind(c))
	assert.Equal(t, []string{"evt.customer.deleted"}, c.keys)

	c = &erasureConsumer{err: errors.New("no")}
	require.ErrorContains(t, NewErasureHandler(&fakeEraser{}).Bind(c), "failed to bind evt.customer.deleted")
}
