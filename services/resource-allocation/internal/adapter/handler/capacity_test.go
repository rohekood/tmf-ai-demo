package handler_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/resource-allocation/internal/adapter/handler"
	"tmf/services/resource-allocation/internal/core/domain"
)

type poolCapacityStub struct {
	capacity domain.Capacity
	err      error
	asked    []string
}

func (p *poolCapacityStub) PoolCapacity(_ context.Context, resourceType string) (domain.Capacity, error) {
	p.asked = append(p.asked, resourceType)
	return p.capacity, p.err
}

type queueSent struct {
	queue, correlationID string
	body                 map[string]any
}

type queueReplierStub struct {
	got []queueSent
	err error
}

func (r *queueReplierStub) PublishToQueue(_ context.Context, queue, correlationID string, body any) error {
	raw, _ := json.Marshal(body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	r.got = append(r.got, queueSent{queue, correlationID, m})
	return r.err
}

func rpcCtx(replyTo, correlationID string) context.Context {
	ctx := context.Background()
	if replyTo != "" {
		ctx = context.WithValue(ctx, rabbitmq.ContextKeyReplyTo, replyTo)
	}
	if correlationID != "" {
		ctx = context.WithValue(ctx, rabbitmq.ContextKeyAMQPCorrelationID, correlationID)
	}
	return ctx
}

const capacityRequest = `{"locationId":"CABINET_BERLIN_05","resourceType":"OLT_PORT","requestId":"r-1"}`

func TestHandleCapacity_RepliesWithThePoolOnTheCallersQueue(t *testing.T) {
	pools := &poolCapacityStub{capacity: domain.Capacity{Total: 8, Used: 3, Free: 5}}
	rep := &queueReplierStub{}

	err := handler.NewCapacity(pools, rep).HandleCapacity(rpcCtx("amq.rabbitmq.reply-to.x", "corr-1"), []byte(capacityRequest))

	require.NoError(t, err)
	assert.Equal(t, []string{"OLT_PORT"}, pools.asked, "the location is not a pool dimension and is ignored")
	assert.Equal(t, []queueSent{{"amq.rabbitmq.reply-to.x", "corr-1",
		map[string]any{"total": float64(8), "used": float64(3), "reserved": float64(0), "free": float64(5)}}}, rep.got)
}

// The answer is a pure read of the pools, so a redelivery answers again.
func TestHandleCapacity_RedeliveryAnswersAgain(t *testing.T) {
	rep := &queueReplierStub{}
	h := handler.NewCapacity(&poolCapacityStub{}, rep)

	require.NoError(t, h.HandleCapacity(rpcCtx("q", "c"), []byte(capacityRequest)))
	require.NoError(t, h.HandleCapacity(rpcCtx("q", "c"), []byte(capacityRequest)))

	assert.Len(t, rep.got, 2)
}

func TestHandleCapacity_UnreadableRequestIsDeadLettered(t *testing.T) {
	pools, rep := &poolCapacityStub{}, &queueReplierStub{}

	err := handler.NewCapacity(pools, rep).HandleCapacity(rpcCtx("q", "c"), []byte(`{`))

	require.Error(t, err)
	assert.True(t, rabbitmq.IsPermanent(err), "a payload that is not JSON is never retried")
	assert.Empty(t, pools.asked)
	assert.Empty(t, rep.got)
}

func TestHandleCapacity_NoReplyAddressIsDeadLettered(t *testing.T) {
	for name, ctx := range map[string]context.Context{
		"no reply-to":       rpcCtx("", "c"),
		"no correlation id": rpcCtx("q", ""),
	} {
		t.Run(name, func(t *testing.T) {
			rep := &queueReplierStub{}

			err := handler.NewCapacity(&poolCapacityStub{}, rep).HandleCapacity(ctx, []byte(capacityRequest))

			require.Error(t, err)
			assert.True(t, rabbitmq.IsPermanent(err), "a query nobody waits for is never retried")
			assert.Empty(t, rep.got)
		})
	}
}

func TestHandleCapacity_PoolReadFailureIsRetried(t *testing.T) {
	boom := errors.New("db down")
	rep := &queueReplierStub{}

	err := handler.NewCapacity(&poolCapacityStub{err: boom}, rep).HandleCapacity(rpcCtx("q", "c"), []byte(capacityRequest))

	assert.ErrorIs(t, err, boom)
	assert.False(t, rabbitmq.IsPermanent(err))
	assert.Empty(t, rep.got)
}

func TestHandleCapacity_PublishFailureIsRetried(t *testing.T) {
	boom := errors.New("broker down")

	err := handler.NewCapacity(&poolCapacityStub{}, &queueReplierStub{err: boom}).HandleCapacity(rpcCtx("q", "c"), []byte(capacityRequest))

	assert.ErrorIs(t, err, boom)
}
