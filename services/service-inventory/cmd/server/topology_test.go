package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	amqp "github.com/rabbitmq/amqp091-go"

	prabbit "tmf/pkg/rabbitmq"
	"tmf/pkg/rabbitmq/topologytest"
)

// TestRun_ConsumedQueuesMatchDefinitions runs the real setup with a recording constructor: the
// queues it consumes must be the expected ones and be provisioned in
// scripts/rabbitmq/definitions.json.
func TestRun_ConsumedQueuesMatchDefinitions(t *testing.T) {
	var rec topologytest.Recorder
	// The erasure queue and its binding are not provisioned in definitions.json yet (the file is
	// shared and changed by its own follow-up task, see docs/ARCHITECTURE.md "Erasure topology"), so
	// it is recorded apart; the recorder checks the others against the file.
	var erasureQueues []string
	orig := newConsumerFunc
	newConsumerFunc = func(conn *amqp.Connection, exchange, queue string, opts ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
		if queue == defaultErasureQueue {
			erasureQueues = append(erasureQueues, queue)
			return fakeConsumer{calls: new(int), failOn: new(int)}, nil
		}
		return rec.NewConsumerWithConnection(conn, exchange, queue, opts...)
	}
	defer func() { newConsumerFunc = orig }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, testEnv) }()

	require.True(t, rec.Await(2, 60*time.Second), "consumers recorded: %v", rec.Queues())
	cancel()
	require.NoError(t, <-done)

	assert.Equal(t, []string{"q.service-inventory.customer.erasure"}, erasureQueues,
		"the service consumes the queue of the erasure contract (PERSONAL_DATA.md 4.3)")
	topologytest.AssertConsumes(t, &rec, "q.service.inventory", "q.service.inventory.cancel")
	// The service order state events reach this queue, Order Management's fulfilment queue and
	// Assurance's fallout queue, and nothing else.
	assert.ElementsMatch(t, []string{"q.service.inventory", "q.order.management.fulfilment", "q.assurance.service"},
		topologytest.Routes(t, "ex.domain.service", "evt.service.order.state.changed"))
	// The product order cancel reaches this queue next to the other order consumers' queues.
	assert.Contains(t, topologytest.Routes(t, "ex.domain.order", "evt.order.management.cancelled"), "q.service.inventory.cancel")
}

// The broker of the compose stack and of production is provisioned from definitions.json alone
// (its queues are declared passively), so a binding missing there silently drops every
// evt.service.order.state.changed and no completed service order ever produces a service.
// (TestMain runs the tests in the service directory, hence the relative path.)
func TestDefinitionsBindTheServiceFlow(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "rabbitmq", "definitions.json"))
	require.NoError(t, err)
	var defs struct {
		Exchanges []struct {
			Name string `json:"name"`
		} `json:"exchanges"`
		Queues []struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		} `json:"queues"`
		Bindings []struct {
			Source      string `json:"source"`
			Destination string `json:"destination"`
			Key         string `json:"routing_key"`
		} `json:"bindings"`
	}
	require.NoError(t, json.Unmarshal(raw, &defs))
	got := map[string]bool{}
	for _, b := range defs.Bindings {
		got[b.Source+" -> "+b.Destination+" : "+b.Key] = true
	}
	for _, want := range []string{
		"ex.domain.service -> q.service.inventory : evt.service.order.state.changed",
		"q.service.inventory.dlx -> q.service.inventory.dlq : ",
		"ex.domain.order -> q.service.inventory.cancel : evt.order.management.cancelled",
		"q.service.inventory.cancel.dlx -> q.service.inventory.cancel.dlq : ",
	} {
		assert.True(t, got[want], "definitions.json lacks the binding %s", want)
	}
	exchanges := map[string]bool{}
	for _, e := range defs.Exchanges {
		exchanges[e.Name] = true
	}
	assert.True(t, exchanges["q.service.inventory.dlx"], "the dead-letter exchange is declared")
	assert.True(t, exchanges["q.service.inventory.cancel.dlx"], "the cancel queue's dead-letter exchange is declared")
	queues := map[string]map[string]any{}
	for _, q := range defs.Queues {
		queues[q.Name] = q.Arguments
	}
	require.Contains(t, queues, "q.service.inventory")
	assert.Equal(t, "q.service.inventory.dlx", queues["q.service.inventory"]["x-dead-letter-exchange"])
	assert.Contains(t, queues, "q.service.inventory.dlq")
	require.Contains(t, queues, "q.service.inventory.cancel")
	assert.Equal(t, "q.service.inventory.cancel.dlx", queues["q.service.inventory.cancel"]["x-dead-letter-exchange"])
	assert.Contains(t, queues, "q.service.inventory.cancel.dlq")
	// The cancel queue is bound to the cancel event and nothing else.
	for _, b := range defs.Bindings {
		if b.Destination == "q.service.inventory.cancel" {
			assert.Equal(t, "ex.domain.order", b.Source)
			assert.Equal(t, "evt.order.management.cancelled", b.Key)
		}
	}
}
