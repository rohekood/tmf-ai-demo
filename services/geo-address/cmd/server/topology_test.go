package main

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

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
