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

	topologytest.AssertConsumes(t, &rec, "q.quote.cart.priced", "q.quote.cart.updated")
}

// The broker of the compose stack and of production is provisioned from definitions.json alone
// (its queues are declared passively), so a binding missing there silently drops every
// evt.cart.session.priced and no cart is ever quotable.
// (TestMain runs the tests in the service directory, hence the relative path.)
func TestDefinitionsBindTheQuoteFlow(t *testing.T) {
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
		"ex.domain.commerce -> q.quote.cart.priced : evt.cart.session.priced",
		"q.quote.cart.priced.dlx -> q.quote.cart.priced.dlq : ",
		"ex.domain.commerce -> q.quote.cart.updated : evt.cart.session.updated",
		"q.quote.cart.updated.dlx -> q.quote.cart.updated.dlq : ",
	} {
		assert.True(t, got[want], "definitions.json lacks the binding %s", want)
	}
	queues := map[string]map[string]any{}
	for _, q := range defs.Queues {
		queues[q.Name] = q.Arguments
	}
	require.Contains(t, queues, "q.quote.cart.priced")
	assert.Equal(t, "q.quote.cart.priced.dlx", queues["q.quote.cart.priced"]["x-dead-letter-exchange"])
	assert.Contains(t, queues, "q.quote.cart.priced.dlq")
	require.Contains(t, queues, "q.quote.cart.updated")
	assert.Equal(t, "q.quote.cart.updated.dlx", queues["q.quote.cart.updated"]["x-dead-letter-exchange"])
	assert.Contains(t, queues, "q.quote.cart.updated.dlq")
}
