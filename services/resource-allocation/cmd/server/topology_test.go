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
// queue it consumes must be the expected one and be provisioned in scripts/rabbitmq/definitions.json.
func TestRun_ConsumedQueuesMatchDefinitions(t *testing.T) {
	var rec topologytest.Recorder
	orig := newConsumerFunc
	newConsumerFunc = rec.NewConsumerWithConnection
	defer func() { newConsumerFunc = orig }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "allocation_topology")})) }()

	require.True(t, rec.Await(1, 60*time.Second), "consumers recorded: %v", rec.Queues())
	cancel()
	require.NoError(t, <-done)

	topologytest.AssertConsumes(t, &rec, "q.resource.allocation")
}

// The broker of the compose stack and of production is provisioned from definitions.json alone
// (its queues are declared passively), so a binding missing there silently drops every command
// and nothing is ever allocated or released. The queue dead-letters to its own exchange and
// queue (a poisoned event is kept for an operator), and nothing else feeds it.
// (The tests run in cmd/server, hence the relative path.)
func TestDefinitionsBindTheAllocationFlow(t *testing.T) {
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

	assert.Equal(t, "q.resource.allocation", allocationQueue)
	assert.Equal(t, "ex.domain.resource", resourceExchange)

	fed := map[string]bool{}
	for _, b := range defs.Bindings {
		if b.Destination == allocationQueue {
			assert.Equal(t, "queue", b.DestinationType)
			fed[b.Source+" : "+b.Key] = true
		}
	}
	assert.Equal(t, map[string]bool{
		"ex.domain.resource : cmd.resource.order.create": true,
		"ex.domain.resource : cmd.resource.order.cancel": true,
	}, fed, "the queue is bound to the two commands and nothing else")

	dead := false
	for _, b := range defs.Bindings {
		dead = dead || (b.Source == "q.resource.allocation.dlx" && b.Destination == "q.resource.allocation.dlq" && b.Key == "")
	}
	assert.True(t, dead, "the dead-letter exchange feeds the dead-letter queue")

	queues := map[string]map[string]any{}
	for _, q := range defs.Queues {
		queues[q.Name] = q.Arguments
		if q.Name == allocationQueue || q.Name == allocationQueue+".dlq" {
			assert.True(t, q.Durable, q.Name)
			assert.False(t, q.AutoDelete, q.Name)
		}
	}
	require.Contains(t, queues, allocationQueue)
	assert.Equal(t, "q.resource.allocation.dlx", queues[allocationQueue]["x-dead-letter-exchange"])
	assert.Contains(t, queues, "q.resource.allocation.dlq")

	found := map[string]string{}
	for _, e := range defs.Exchanges {
		if e.Name == "q.resource.allocation.dlx" || e.Name == resourceExchange {
			found[e.Name] += e.Type
			assert.True(t, e.Durable, e.Name)
			assert.False(t, e.AutoDelete, e.Name)
		}
	}
	assert.Equal(t, map[string]string{"q.resource.allocation.dlx": "fanout", resourceExchange: "topic"}, found,
		"both exchanges are declared exactly once")
}
