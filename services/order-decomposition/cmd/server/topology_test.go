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
	env := func(k string) string {
		if k == erasureQueueEnv {
			return "q.order-decomposition.customer.erasure"
		}
		return erasureTestEnv(k)
	}
	go func() { done <- run(ctx, env) }()

	require.True(t, rec.Await(3, 60*time.Second), "consumers recorded: %v", rec.Queues())
	cancel()
	require.NoError(t, <-done)

	topologytest.AssertConsumes(t, &rec, "q.order.decomposition", "q.order.decomposition.catalog", "q.order-decomposition.customer.erasure")
}

// The broker of the compose stack and of production is provisioned from definitions.json alone
// (its queues are declared passively), so a binding missing there silently drops every
// evt.order.management.completed and no order is ever decomposed.
// (TestMain runs the tests in the service directory, hence the relative path.)
func TestDefinitionsBindTheDecompositionFlow(t *testing.T) {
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
		"ex.domain.order -> q.order.decomposition : evt.order.management.completed",
		"ex.domain.order -> q.order.decomposition : evt.order.management.termination.requested",
		"q.order.decomposition.dlx -> q.order.decomposition.dlq : ",
		"ex.domain.service -> q.order.decomposition.catalog : evt.service.specification.created",
		"ex.domain.service -> q.order.decomposition.catalog : evt.service.specification.updated",
		"ex.domain.service -> q.order.decomposition.catalog : evt.service.specification.deleted",
		"q.order.decomposition.catalog.dlx -> q.order.decomposition.catalog.dlq : ",
		"customer.events -> q.order-decomposition.customer.erasure : evt.customer.deleted",
		"q.order-decomposition.customer.erasure.dlx -> q.order-decomposition.customer.erasure.dlq : ",
	} {
		assert.True(t, got[want], "definitions.json lacks the binding %s", want)
	}
	queues := map[string]map[string]any{}
	for _, q := range defs.Queues {
		queues[q.Name] = q.Arguments
	}
	require.Contains(t, queues, "q.order.decomposition")
	assert.Equal(t, "q.order.decomposition.dlx", queues["q.order.decomposition"]["x-dead-letter-exchange"])
	assert.Contains(t, queues, "q.order.decomposition.dlq")
	require.Contains(t, queues, "q.order.decomposition.catalog")
	assert.Equal(t, "q.order.decomposition.catalog.dlx", queues["q.order.decomposition.catalog"]["x-dead-letter-exchange"])
	assert.Contains(t, queues, "q.order.decomposition.catalog.dlq")
	require.Contains(t, queues, "q.order-decomposition.customer.erasure")
	assert.Equal(t, "q.order-decomposition.customer.erasure.dlx", queues["q.order-decomposition.customer.erasure"]["x-dead-letter-exchange"])
	assert.Contains(t, queues, "q.order-decomposition.customer.erasure.dlq")
	exchanges := map[string]bool{}
	for _, e := range defs.Exchanges {
		exchanges[e.Name] = true
	}
	// The command is published to ex.domain.service, which must exist for the relay to publish.
	assert.True(t, exchanges["ex.domain.service"])
	assert.True(t, exchanges["q.order.decomposition.dlx"])
	assert.True(t, exchanges["q.order.decomposition.catalog.dlx"])
	assert.True(t, exchanges["q.order-decomposition.customer.erasure.dlx"])
}
