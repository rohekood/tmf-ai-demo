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
// queue it consumes must be the expected one and be provisioned in
// scripts/rabbitmq/definitions.json (queue, dead-letter exchange and queue).
func TestRun_ConsumedQueuesMatchDefinitions(t *testing.T) {
	var rec topologytest.Recorder
	orig := newConsumerFunc
	newConsumerFunc = rec.NewConsumerWithConnection
	defer func() { newConsumerFunc = orig }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, testEnv(nil)) }()

	require.True(t, rec.Await(3, 60*time.Second), "consumers recorded: %v", rec.Queues())
	cancel()
	require.NoError(t, <-done)

	topologytest.AssertConsumes(t, &rec, "q.credit.rpc", "q.credit.customer", "q.credit-check.customer.erasure")
}

// The broker of the compose stack and of production is provisioned from definitions.json alone
// (its queues are declared passively), so a missing exchange or binding silently drops every
// credit check command and the caller waits for its RPC timeout.
func TestDefinitionsBindTheCreditCheckCommand(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "rabbitmq", "definitions.json"))
	require.NoError(t, err)
	var defs struct {
		Exchanges []struct {
			Name    string `json:"name"`
			Type    string `json:"type"`
			Durable bool   `json:"durable"`
		} `json:"exchanges"`
		Bindings []struct {
			Source      string `json:"source"`
			Destination string `json:"destination"`
			Key         string `json:"routing_key"`
		} `json:"bindings"`
	}
	require.NoError(t, json.Unmarshal(raw, &defs))

	var found bool
	for _, e := range defs.Exchanges {
		if e.Name == "ex.domain.sales" {
			found = true
			assert.Equal(t, "topic", e.Type)
			assert.True(t, e.Durable)
		}
	}
	assert.True(t, found, "definitions.json lacks the exchange ex.domain.sales")

	got := map[string]bool{}
	for _, b := range defs.Bindings {
		got[b.Source+" -> "+b.Destination+" : "+b.Key] = true
	}
	assert.True(t, got["ex.domain.sales -> q.credit.rpc : cmd.credit.check.assess"], "definitions.json lacks the command binding")
	assert.True(t, got["q.credit.rpc.dlx -> q.credit.rpc.dlq : "], "definitions.json lacks the dead-letter binding")
}

// Credit Check learns customer-since dates from customer.events (Customer Management's own
// exchange, not tmf.events), on its own queue with a dead-letter queue. The broker is provisioned
// from definitions.json alone, so a binding missing there silently drops every customer event.
func TestDefinitionsBindTheCustomerEvents(t *testing.T) {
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
		"customer.events -> q.credit.customer : evt.customer.created",
		"customer.events -> q.credit.customer : evt.customer.updated",
		"q.credit.customer.dlx -> q.credit.customer.dlq : ",
		"customer.events -> q.credit-check.customer.erasure : evt.customer.deleted",
		"q.credit-check.customer.erasure.dlx -> q.credit-check.customer.erasure.dlq : ",
	} {
		assert.True(t, got[want], "definitions.json lacks the binding %s", want)
	}
	names := map[string]bool{}
	for _, q := range defs.Queues {
		if q.Name == "q.credit.customer" {
			assert.Equal(t, "q.credit.customer.dlx", q.Arguments["x-dead-letter-exchange"])
		}
		names[q.Name] = true
		if q.Name == "q.credit-check.customer.erasure" {
			assert.Equal(t, "q.credit-check.customer.erasure.dlx", q.Arguments["x-dead-letter-exchange"],
				"a failed erase is dead-lettered, not lost (PERSONAL_DATA.md 4.12)")
		}
	}
	assert.True(t, names["q.credit-check.customer.erasure.dlq"], "the erasure DLQ is provisioned")
}
