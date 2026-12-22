package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq/topologytest"
)

// TestRun_ConsumedQueuesMatchDefinitions runs the real setup with a recording constructor: the
// queues it consumes must be the expected ones and be provisioned in
// scripts/rabbitmq/definitions.json.
func TestRun_ConsumedQueuesMatchDefinitions(t *testing.T) {
	useInfra(t)
	logger, logs := newLogger()
	var rec topologytest.Recorder
	newConsumerFunc = rec.NewConsumerWithConnection

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, logger) }()

	require.Eventually(t, func() bool {
		return strings.Contains(logs.String(), "Product Catalog Management Service Started")
	}, 60*time.Second, 100*time.Millisecond, "service did not start; logs:\n%s", logs.String())
	cancel()
	require.NoError(t, <-done)

	topologytest.AssertConsumes(t, &rec, "catalog_commands", "catalog_queries", "catalog_rpc_queue")
}
