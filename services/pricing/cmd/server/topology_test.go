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

	require.True(t, rec.Await(4, 60*time.Second), "consumers recorded: %v", rec.Queues())
	cancel()
	require.NoError(t, <-done)

	topologytest.AssertConsumes(t, &rec, "q.pricing.cart.events", "q.pricing.catalog.sync", "q.pricing.customer.sync", "q.pricing.campaign.sync")
}

// The broker of the compose stack and of production is provisioned from definitions.json alone
// (its queues are declared passively), so a binding missing there silently drops the messages the
// service depends on: the cart changes and replica events it consumes, and the answer it sends.
// (TestMain runs the tests in the service directory, hence the relative path.)
func TestDefinitionsBindThePricingFlow(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "rabbitmq", "definitions.json"))
	require.NoError(t, err)
	var defs struct {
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
		"ex.domain.commerce -> q.pricing.cart.events : evt.cart.session.updated",
		"catalog_events -> q.pricing.catalog.sync : evt.catalog.offering.#",
		"tmf.events -> q.pricing.customer.sync : evt.customer.created",
		"tmf.events -> q.pricing.customer.sync : evt.customer.updated",
		"tmf.events -> q.pricing.campaign.sync : evt.campaign.created",
		"tmf.events -> q.pricing.campaign.sync : evt.campaign.updated",
		"tmf.events -> q.pricing.campaign.sync : evt.campaign.deleted",
		// The answer: Pricing publishes it to ex.domain.commerce, the cart consumes q.cart.commands.
		"ex.domain.commerce -> q.cart.commands : cmd.cart.price.update",
	} {
		assert.True(t, got[want], "definitions.json lacks the binding %s", want)
	}
}
