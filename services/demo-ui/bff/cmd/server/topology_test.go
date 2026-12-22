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
