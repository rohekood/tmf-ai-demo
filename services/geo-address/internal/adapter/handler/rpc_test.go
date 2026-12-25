package handler_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/geo-address/internal/adapter/handler"
	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/usecase"
)

type published struct {
	queue, correlationID string
	body                 any
}

type fakePublisher struct {
	calls []published
	err   error
}

func (f *fakePublisher) Publish(context.Context, string, string, any) error { return nil }
func (f *fakePublisher) PublishToQueue(_ context.Context, q, c string, body any) error {
	f.calls = append(f.calls, published{q, c, body})
	return f.err
}
func (f *fakePublisher) DeclareTopicExchange(string, bool, bool, bool, bool) error { return nil }
func (f *fakePublisher) Close() error                                              { return nil }

func rpcOver(pub *fakePublisher) *handler.RPC {
	return handler.NewRPC(usecase.New(domain.NewFootprint([]string{"Nowhere"}), testCodec()), pub, slog.Default())
}

func replyCtx() context.Context {
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyReplyTo, "amq.rabbitmq.reply-to.x")
	return context.WithValue(ctx, rabbitmq.ContextKeyAMQPCorrelationID, "corr-1")
}

func TestRPCAnswers(t *testing.T) {
	for name, tc := range map[string]struct {
		payload string
		want    map[string]any
	}{
		"in footprint":     {`{"address":{"street":"Main St","number":"1","city":"Berlin","zip":"10115"},"requestId":"r"}`, map[string]any{"inFootprint": true, "zoneId": "ZONE_A", "technology": "GPON"}},
		"out of footprint": {`{"address":{"street":"Main St","city":"Nowhere"}}`, map[string]any{"inFootprint": false, "reason": "OUT_OF_FOOTPRINT"}},
		"invalid address":  {`{"address":{"city":"Berlin"}}`, map[string]any{"inFootprint": false, "reason": "INVALID_ADDRESS"}},
		"not json":         {`{`, map[string]any{"inFootprint": false, "reason": "INVALID_ADDRESS"}},
	} {
		t.Run(name, func(t *testing.T) {
			pub := &fakePublisher{}
			require.NoError(t, rpcOver(pub).HandleGeographyCheck(replyCtx(), []byte(tc.payload)))
			require.Len(t, pub.calls, 1)
			assert.Equal(t, "amq.rabbitmq.reply-to.x", pub.calls[0].queue)
			assert.Equal(t, "corr-1", pub.calls[0].correlationID)
			assert.Equal(t, tc.want, asMap(t, pub.calls[0].body))
		})
	}
}

func TestRPCWithoutReplyDestinationIsPermanent(t *testing.T) {
	pub := &fakePublisher{}
	err := rpcOver(pub).HandleGeographyCheck(context.Background(), []byte(`{}`))
	assert.True(t, rabbitmq.IsPermanent(err))
	assert.Empty(t, pub.calls)
}

func TestRPCReturnsPublishFailureForRetry(t *testing.T) {
	boom := errors.New("publish failed")
	err := rpcOver(&fakePublisher{err: boom}).HandleGeographyCheck(replyCtx(), []byte(`{"address":{"street":"S","city":"C"}}`))
	assert.ErrorIs(t, err, boom)
}

type fakeConsumer struct {
	key string
	err error
}

func (f *fakeConsumer) Subscribe(key string, _ rabbitmq.ConsumerHandler) error {
	f.key = key
	return f.err
}
func (*fakeConsumer) Close() error { return nil }

func TestRPCBind(t *testing.T) {
	c := &fakeConsumer{}
	require.NoError(t, rpcOver(&fakePublisher{}).Bind(c))
	assert.Equal(t, "query.gis.geography.check", c.key)

	err := rpcOver(&fakePublisher{}).Bind(&fakeConsumer{err: errors.New("refused")})
	assert.ErrorContains(t, err, "failed to bind query.gis.geography.check")
}

func asMap(t *testing.T, v any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	return m
}
