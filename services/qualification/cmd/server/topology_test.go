package main

import (
	"context"
	"testing"
	"time"

	"tmf/pkg/rabbitmq/topologytest"
)

// TestRun_ConsumedQueuesMatchDefinitions runs the real setup with a recording constructor: the
// queues it consumes must be the expected ones and be provisioned in
// scripts/rabbitmq/definitions.json.
func TestRun_ConsumedQueuesMatchDefinitions(t *testing.T) {
	f := &fakes{}
	f.install(t)
	var rec topologytest.Recorder
	newConsumerFunc = rec.NewConsumerWithConnection

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, env(map[string]string{"POSTGRES_URL": newDB(t), "REDIS_ADDR": "127.0.0.1:1"}))
	}()

	if !rec.Await(2, 60*time.Second) {
		t.Fatalf("consumers recorded: %v", rec.Queues())
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run returned %v", err)
	}

	topologytest.AssertConsumes(t, &rec, "q.qual.command", "q.qual.rpc")
}
