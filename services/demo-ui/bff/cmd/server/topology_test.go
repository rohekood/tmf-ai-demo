package main

import (
	"net/http"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"tmf/pkg/rabbitmq"
	"tmf/pkg/rabbitmq/topologytest"
)

// TestRun_ConsumedQueuesMatchDefinitions runs the real run() with a recording consumer
// constructor: the queue it consumes must be the expected one and be provisioned in
// scripts/rabbitmq/definitions.json.
func TestRun_ConsumedQueuesMatchDefinitions(t *testing.T) {
	stubDeps(t)
	t.Setenv("EVENTS_QUEUE_MODE", "shared") // the provisioned queue is only consumed in shared mode
	var rec topologytest.Recorder
	newConsumerFunc = func(_, _, queue string, _ ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, <-chan *amqp.Error, error) {
		return rec.Record(queue), make(chan *amqp.Error), nil
	}
	served := make(chan struct{})
	listenAndServeFunc = func(*http.Server) error {
		close(served)
		return http.ErrServerClosed
	}
	done := make(chan error, 1)
	go func() { done <- run() }()

	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("run() never reached ListenAndServe")
	}
	interruptSelf(t)
	if err := <-done; err != nil {
		t.Fatalf("run() = %v", err)
	}

	topologytest.AssertConsumes(t, &rec, "q.bff.events")
}

// In the default (exclusive) mode run() asks for a per-replica queue (empty name), so
// every replica receives every event, and consumes no provisioned queue.
func TestRun_DefaultModeConsumesPerReplicaQueue(t *testing.T) {
	stubDeps(t)
	t.Setenv("EVENTS_QUEUE_MODE", "")
	queues := make(chan string, 1)
	newConsumerFunc = func(_, _, queue string, _ ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, <-chan *amqp.Error, error) {
		queues <- queue
		return &mockConsumer{}, make(chan *amqp.Error), nil
	}
	served := make(chan struct{})
	listenAndServeFunc = func(*http.Server) error {
		close(served)
		return http.ErrServerClosed
	}
	done := make(chan error, 1)
	go func() { done <- run() }()
	<-served
	interruptSelf(t)
	if err := <-done; err != nil {
		t.Fatalf("run() = %v", err)
	}
	if q := <-queues; q != "" {
		t.Errorf("exclusive mode must pass an empty queue name, got %q", q)
	}
}
