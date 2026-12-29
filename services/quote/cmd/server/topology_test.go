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

	"tmf/pkg/erasure"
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

	require.True(t, rec.Await(3, 60*time.Second), "consumers recorded: %v", rec.Queues())
	cancel()
	require.NoError(t, <-done)

	topologytest.AssertConsumes(t, &rec, "q.quote.cart.priced", "q.quote.cart.updated", "q.quote.customer.erasure")
	// evt.customer.deleted reaches Quote's own erasure queue (with its dead-letter chain), and the
	// confirmation it publishes reaches Customer Management's completion ledger.
	assert.Contains(t, topologytest.Routes(t, "customer.events", "evt.customer.deleted"), "q.quote.customer.erasure")
	assert.Equal(t, []string{"q.customer.management.erasure.confirmations"}, topologytest.Routes(t, erasure.ConfirmationExchange, erasure.ConfirmationRoutingKey))
	topologytest.AssertDefinitions(t, "q.quote.customer.erasure")
	assert.Equal(t, "customer.events", customerExchange)
	assert.Equal(t, "evt.customer.deleted", evtCustomerDeleted)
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
