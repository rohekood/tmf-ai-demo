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

	"tmf/pkg/rabbitmq/topologytest"
)

// TestRun_ConsumedQueuesMatchDefinitions runs the real setup with a recording constructor: the
// queues it consumes must be the expected ones and be provisioned in
// scripts/rabbitmq/definitions.json.
func TestRun_ConsumedQueuesMatchDefinitions(t *testing.T) {
	var rec topologytest.Recorder
	orig := newConsumerFunc
	newConsumerFunc = rec.NewConsumerWithConnection
	defer func() { newConsumerFunc = orig }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, testEnv) }()

	require.True(t, rec.Await(2, 60*time.Second), "consumers recorded: %v", rec.Queues())
	cancel()
	require.NoError(t, <-done)

	topologytest.AssertConsumes(t, &rec, "q.resource.inventory", "q.resource.inventory.activation")
	// The completed order is also Service Ordering's answer queue; the cancelled one is this
	// queue's alone. Nothing else is bound to either.
	assert.ElementsMatch(t, []string{"q.resource.inventory", "q.service.ordering.resource"},
		topologytest.Routes(t, "ex.domain.resource", "evt.resource.order.completed"))
	assert.Equal(t, []string{"q.resource.inventory"}, topologytest.Routes(t, "ex.domain.resource", "evt.resource.order.cancelled"))
	// The activation result is also Service Ordering's (it completes the service order on it); the
	// failed one is not bound here (the cancellation that follows it retires the resources).
	assert.ElementsMatch(t, []string{"q.resource.inventory.activation", "q.service.ordering.activation"},
		topologytest.Routes(t, "ex.domain.service", "evt.service.activation.completed"))
	assert.Equal(t, []string{"q.service.ordering.activation"}, topologytest.Routes(t, "ex.domain.service", "evt.service.activation.failed"))
}

// The broker of the compose stack and of production is provisioned from definitions.json alone
// (its queues are declared passively), so a binding missing there silently drops every
// evt.resource.order.completed and .cancelled and no resource order ever reaches the inventory.
// (TestMain runs the tests in the service directory, hence the relative path.)
func TestDefinitionsBindTheResourceFlow(t *testing.T) {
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
		"ex.domain.resource -> q.resource.inventory : evt.resource.order.completed",
		"ex.domain.resource -> q.resource.inventory : evt.resource.order.cancelled",
		"q.resource.inventory.dlx -> q.resource.inventory.dlq : ",
		"ex.domain.service -> q.resource.inventory.activation : evt.service.activation.completed",
		"q.resource.inventory.activation.dlx -> q.resource.inventory.activation.dlq : ",
	} {
		assert.True(t, got[want], "definitions.json lacks the binding %s", want)
	}
	exchanges := map[string]bool{}
	for _, e := range defs.Exchanges {
		exchanges[e.Name] = true
	}
	assert.True(t, exchanges["q.resource.inventory.dlx"], "the dead-letter exchange is declared")
	assert.True(t, exchanges["q.resource.inventory.activation.dlx"], "the activation queue's dead-letter exchange is declared")
	// Nothing but the completed result feeds the activation queue.
	for _, b := range defs.Bindings {
		if b.Destination == "q.resource.inventory.activation" {
			assert.Equal(t, "ex.domain.service", b.Source)
			assert.Equal(t, "evt.service.activation.completed", b.Key)
		}
	}
	queues := map[string]map[string]any{}
	for _, q := range defs.Queues {
		queues[q.Name] = q.Arguments
	}
	require.Contains(t, queues, "q.resource.inventory")
	assert.Equal(t, "q.resource.inventory.dlx", queues["q.resource.inventory"]["x-dead-letter-exchange"])
	assert.Contains(t, queues, "q.resource.inventory.dlq")
	require.Contains(t, queues, "q.resource.inventory.activation")
	assert.Equal(t, "q.resource.inventory.activation.dlx", queues["q.resource.inventory.activation"]["x-dead-letter-exchange"])
	assert.Contains(t, queues, "q.resource.inventory.activation.dlq")
}
