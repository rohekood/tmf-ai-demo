package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/pkg/rabbitmq/topologytest"
)

// The broker of the compose stack and of production is provisioned from definitions.json alone,
// so the exchange the relay publishes to must be declared there. Publishing to a missing exchange
// closes the channel and every event would end up FAILED, then DEAD. A publish with no queue
// bound is dropped by the broker without an error (the relay does not publish mandatory), so the
// completion event is bound to q.workforce.completed together with its dead-letter chain, and
// any other consumer adds its queue and binding there and to the list below.
// (TestMain runs the tests in the service directory, hence the relative path.)
func TestDefinitionsDeclareTheEventsExchangeAndTheCompletionQueue(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "scripts", "rabbitmq", "definitions.json"))
	require.NoError(t, err)
	type queue struct {
		Name       string         `json:"name"`
		Durable    bool           `json:"durable"`
		AutoDelete bool           `json:"auto_delete"`
		Arguments  map[string]any `json:"arguments"`
	}
	var defs struct {
		Exchanges []struct {
			Name       string `json:"name"`
			Type       string `json:"type"`
			Durable    bool   `json:"durable"`
			AutoDelete bool   `json:"auto_delete"`
			Internal   bool   `json:"internal"`
		} `json:"exchanges"`
		Queues   []queue `json:"queues"`
		Bindings []struct {
			Source      string `json:"source"`
			Destination string `json:"destination"`
			Key         string `json:"routing_key"`
		} `json:"bindings"`
	}
	require.NoError(t, json.Unmarshal(raw, &defs))

	assert.Equal(t, "ex.domain.workforce", eventsExchange)
	found := 0
	for _, e := range defs.Exchanges {
		if e.Name == eventsExchange {
			found++
			assert.Equal(t, "topic", e.Type)
			assert.True(t, e.Durable)
			assert.False(t, e.AutoDelete)
			assert.False(t, e.Internal, "the relay must be able to publish to it")
		}
	}
	assert.Equal(t, 1, found, "definitions.json must declare %s exactly once", eventsExchange)

	bound := map[string]bool{}
	for _, b := range defs.Bindings {
		if b.Source == eventsExchange {
			bound[b.Destination+" : "+b.Key] = true
		}
	}
	assert.Equal(t, map[string]bool{"q.workforce.completed : evt.workorder.completed": true}, bound,
		"a consumer is bound together with its queue: add it to this test")

	queues := map[string]queue{}
	for _, q := range defs.Queues {
		queues[q.Name] = q
	}
	completed, ok := queues["q.workforce.completed"]
	require.True(t, ok, "the completion queue is declared")
	assert.True(t, completed.Durable)
	assert.False(t, completed.AutoDelete)
	assert.Equal(t, "q.workforce.completed.dlx", completed.Arguments["x-dead-letter-exchange"])
	assert.Contains(t, queues, "q.workforce.completed.dlq")
	dlxBound := false
	for _, b := range defs.Bindings {
		dlxBound = dlxBound || (b.Source == "q.workforce.completed.dlx" && b.Destination == "q.workforce.completed.dlq")
	}
	assert.True(t, dlxBound, "the dead-letter exchange feeds the dead-letter queue")
}

// TestRun_ConsumedQueuesMatchDefinitions runs the real setup with a recording constructor: the
// queue it consumes must be the expected one and be provisioned in scripts/rabbitmq/definitions.json
// with the exact arguments the consumer declares.
func TestRun_ConsumedQueuesMatchDefinitions(t *testing.T) {
	var rec, erasureRec topologytest.Recorder
	orig := newConsumerFunc
	// The erasure queue (q.appointment.customer.erasure) is recorded apart: its provisioning in
	// scripts/rabbitmq/definitions.json is a follow-up of this task (the file is shared with the
	// gitops charts), so AssertConsumes, which checks definitions.json, cannot name it yet.
	newConsumerFunc = func(conn *amqp.Connection, exchange, queue string, opts ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error) {
		if queue == defaultErasureQueue {
			return erasureRec.NewConsumerWithConnection(conn, exchange, queue, opts...)
		}
		return rec.NewConsumerWithConnection(conn, exchange, queue, opts...)
	}
	defer func() { newConsumerFunc = orig }()

	_, stop, done, _ := startRun(t)
	require.True(t, rec.Await(1, 60*time.Second), "consumers recorded: %v", rec.Queues())
	require.True(t, erasureRec.Await(1, 60*time.Second), "consumers recorded: %v", erasureRec.Queues())
	stop()
	require.NoError(t, <-done)

	topologytest.AssertConsumes(t, &rec, "q.appointment.order.cancel")
	assert.Contains(t, topologytest.Routes(t, orderExchange, "evt.order.management.cancelled"), "q.appointment.order.cancel")
	assert.Equal(t, []string{"q.appointment.customer.erasure"}, erasureRec.Queues())
}

// The queue of cancelled product orders is provisioned by definitions.json alone: bound to the
// order exchange for evt.order.management.cancelled only, dead-lettering to its own exchange and
// queue (a poisoned event is kept for an operator).
func TestDefinitionsBindTheOrderCancelQueue(t *testing.T) {
	assert.Equal(t, "q.appointment.order.cancel", orderCancelQueue)
	assert.Equal(t, "ex.domain.order", orderExchange)
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "scripts", "rabbitmq", "definitions.json"))
	require.NoError(t, err)
	var defs struct {
		Exchanges []struct {
			Name       string `json:"name"`
			Type       string `json:"type"`
			Durable    bool   `json:"durable"`
			AutoDelete bool   `json:"auto_delete"`
		} `json:"exchanges"`
		Queues []struct {
			Name       string         `json:"name"`
			Durable    bool           `json:"durable"`
			AutoDelete bool           `json:"auto_delete"`
			Arguments  map[string]any `json:"arguments"`
		} `json:"queues"`
		Bindings []struct {
			Source          string `json:"source"`
			Destination     string `json:"destination"`
			DestinationType string `json:"destination_type"`
			Key             string `json:"routing_key"`
		} `json:"bindings"`
	}
	require.NoError(t, json.Unmarshal(raw, &defs))

	fed := map[string]bool{}
	for _, b := range defs.Bindings {
		if b.Destination == orderCancelQueue {
			assert.Equal(t, "queue", b.DestinationType)
			fed[b.Source+" : "+b.Key] = true
		}
	}
	assert.Equal(t, map[string]bool{"ex.domain.order : evt.order.management.cancelled": true}, fed)

	queues := map[string]map[string]any{}
	for _, q := range defs.Queues {
		queues[q.Name] = q.Arguments
		if q.Name == orderCancelQueue || q.Name == orderCancelQueue+".dlq" {
			assert.True(t, q.Durable, q.Name)
			assert.False(t, q.AutoDelete, q.Name)
		}
	}
	require.Contains(t, queues, orderCancelQueue)
	assert.Equal(t, map[string]any{"x-dead-letter-exchange": "q.appointment.order.cancel.dlx"}, queues[orderCancelQueue])
	assert.Contains(t, queues, "q.appointment.order.cancel.dlq")
	dead, dlx := false, 0
	for _, b := range defs.Bindings {
		dead = dead || (b.Source == "q.appointment.order.cancel.dlx" && b.Destination == "q.appointment.order.cancel.dlq" && b.Key == "")
	}
	for _, e := range defs.Exchanges {
		if e.Name == "q.appointment.order.cancel.dlx" {
			dlx++
			assert.Equal(t, "fanout", e.Type)
			assert.True(t, e.Durable)
			assert.False(t, e.AutoDelete)
		}
	}
	assert.True(t, dead, "the dead-letter exchange feeds the dead-letter queue")
	assert.Equal(t, 1, dlx)
}
