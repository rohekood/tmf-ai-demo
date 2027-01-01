package handler_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/customer-engagement/internal/adapter/handler"
)

type fakeErase struct {
	ids []string
	err error
}

func (f *fakeErase) EraseCustomer(_ context.Context, id string) error {
	f.ids = append(f.ids, id)
	return f.err
}

type recordingConsumer struct {
	topics []string
	err    error
}

func (r *recordingConsumer) Subscribe(topic string, _ rabbitmq.ConsumerHandler) error {
	r.topics = append(r.topics, topic)
	return r.err
}
func (r *recordingConsumer) Close() error { return nil }

func TestErasureHandler_ErasesTheCustomerOfTheEvent(t *testing.T) {
	uc := &fakeErase{}
	h := handler.NewErasureHandler(uc)

	require.NoError(t, h.HandleCustomerDeleted(context.Background(), []byte(`{"id":"cust-1"}`)))

	assert.Equal(t, []string{"cust-1"}, uc.ids)
}

func TestErasureHandler_MalformedIsPermanentAndFailuresRetry(t *testing.T) {
	uc := &fakeErase{}
	h := handler.NewErasureHandler(uc)
	for _, body := range []string{`not json`, `{"id":42}`, `{"id":"  "}`, `[]`} {
		err := h.HandleCustomerDeleted(context.Background(), []byte(body))
		require.Error(t, err, body)
		assert.True(t, rabbitmq.IsPermanent(err), "%s: dead-lettered without retries", body)
	}
	assert.Empty(t, uc.ids)

	uc.err = errors.New("db down")
	err := h.HandleCustomerDeleted(context.Background(), []byte(`{"id":"cust-1"}`))
	require.Error(t, err)
	assert.False(t, rabbitmq.IsPermanent(err), "a database failure is retried")
}

func TestErasureHandler_BindSubscribesToCustomerDeleted(t *testing.T) {
	h := handler.NewErasureHandler(&fakeErase{})
	c := &recordingConsumer{}
	require.NoError(t, h.Bind(c))
	assert.Equal(t, []string{"evt.customer.deleted"}, c.topics)

	c = &recordingConsumer{err: errors.New("no")}
	assert.ErrorContains(t, h.Bind(c), "failed to bind evt.customer.deleted")
}
