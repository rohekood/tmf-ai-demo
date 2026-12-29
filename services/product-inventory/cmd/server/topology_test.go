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

	topologytest.AssertConsumes(t, &rec, "q.product.inventory", "q.product-inventory.customer.erasure")
}

// The broker of the compose stack and of production is provisioned from definitions.json alone
// (its queues are declared passively), so a binding missing there silently drops every
// evt.order.management.completed and no order ever produces a product.
// (TestMain runs the tests in the service directory, hence the relative path.)
func TestDefinitionsBindTheProductFlow(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "rabbitmq", "definitions.json"))
	require.NoError(t, err)
	var defs struct {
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
		"ex.domain.order -> q.product.inventory : evt.order.management.completed",
		"ex.domain.order -> q.product.inventory : evt.order.management.termination.requested",
		"q.product.inventory.dlx -> q.product.inventory.dlq : ",
		"customer.events -> q.product-inventory.customer.erasure : evt.customer.deleted",
		"q.product-inventory.customer.erasure.dlx -> q.product-inventory.customer.erasure.dlq : ",
	} {
		assert.True(t, got[want], "definitions.json lacks the binding %s", want)
	}
	assert.False(t, got["ex.domain.order -> q.product.inventory : evt.order.saga.status.changed"],
		"the saga's status event no longer feeds Product Inventory: it reads the order-completed event")
	queues := map[string]map[string]any{}
	for _, q := range defs.Queues {
		queues[q.Name] = q.Arguments
	}
	require.Contains(t, queues, "q.product.inventory")
	assert.Equal(t, "q.product.inventory.dlx", queues["q.product.inventory"]["x-dead-letter-exchange"])
	assert.Contains(t, queues, "q.product.inventory.dlq")
	require.Contains(t, queues, "q.product-inventory.customer.erasure")
	assert.Equal(t, "q.product-inventory.customer.erasure.dlx", queues["q.product-inventory.customer.erasure"]["x-dead-letter-exchange"],
		"a failed erase is dead-lettered, not lost (PERSONAL_DATA.md 4.12)")
	assert.Contains(t, queues, "q.product-inventory.customer.erasure.dlq")
}
