package main

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/pkg/rabbitmq/topologytest"
)

// TestRun_ConsumedQueueMatchesDefinitions runs the real setup with a recording constructor: the
// queue it consumes must be provisioned in scripts/rabbitmq/definitions.json and bound to the
// geography query.
func TestRun_ConsumedQueueMatchesDefinitions(t *testing.T) {
	var rec topologytest.Recorder
	orig := newConsumerFunc
	newConsumerFunc = rec.NewConsumerWithConnection
	defer func() { newConsumerFunc = orig }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, testEnv(nil)) }()

	require.True(t, rec.Await(1, 60*time.Second), "consumers recorded: %v", rec.Queues())
	cancel()
	require.NoError(t, <-done)

	topologytest.AssertConsumes(t, &rec, "q.geo.address.rpc")

}

// The queue bounds the backlog it collects while no replica runs, and the broker definitions say
// the same (AssertConsumes above compares the declared arguments with definitions.json).
func TestRPCQueueBoundsTheBacklog(t *testing.T) {
	q, dlq := rabbitmq.QueueArguments(rpcQueue,
		rabbitmq.WithQueueMessageTTL(rpcQueueTTL), rabbitmq.WithDeadLetterQueueMaxLength(rpcDLQMaxLength))
	require.EqualValues(t, 15000, q["x-message-ttl"])
	require.EqualValues(t, 1000, dlq["x-max-length"])
	// Longer than qualification's 10 s caller timeout, or live queries would expire.
	require.Greater(t, rpcQueueTTL, 10*time.Second)
}
