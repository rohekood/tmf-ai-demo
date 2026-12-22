package main

import (
	"context"
	"testing"
	"time"

	"tmf/pkg/rabbitmq/topologytest"
)

// TestRun_ConsumedQueuesMatchDefinitions runs the real setup with a recording constructor: the
// queue it consumes must be the expected one and be provisioned in
// scripts/rabbitmq/definitions.json.
func TestRun_ConsumedQueuesMatchDefinitions(t *testing.T) {
	swapConstructors(t, &fakeConsumer{}, nil, &fakePublisher{}, nil)
	var rec topologytest.Recorder
	newConsumerFunc = rec.NewConsumerWithConnection
	logger, _ := newLogger()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, "amqp://ignored", logger) }()

	if !rec.Await(1, 60*time.Second) {
		t.Fatalf("consumers recorded: %v", rec.Queues())
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run returned %v", err)
	}

	topologytest.AssertConsumes(t, &rec, "q.mock.billing")
}
