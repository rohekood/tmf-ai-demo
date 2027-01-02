package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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
	go func() { done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "inv_topology")})) }()

	require.True(t, rec.Await(1, 60*time.Second), "consumers recorded: %v", rec.Queues())
	cancel()
	require.NoError(t, <-done)

	topologytest.AssertConsumes(t, &rec, "q.billing.invoicing")
}

// With the erasure consumer on, the queue it consumes is the provisioned one too.
func TestRun_ErasureQueueMatchesDefinitions(t *testing.T) {
	var rec topologytest.Recorder
	orig := newConsumerFunc
	newConsumerFunc = rec.NewConsumerWithConnection
	defer func() { newConsumerFunc = orig }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(envWithErasure(newDatabase(t, "inv_topology_er"), testErasureQueue)))
	}()

	require.True(t, rec.Await(2, 60*time.Second), "consumers recorded: %v", rec.Queues())
	cancel()
	require.NoError(t, <-done)

	topologytest.AssertConsumes(t, &rec, "q.billing.invoicing", testErasureQueue)
}

// The broker of the compose stack and of production is provisioned from definitions.json alone
// (its queues are declared passively), so a binding missing there silently drops the termination
// event (an ended product keeps being billed) or the order completed event (the recurring charges of
// the order are held back for ever). The queue dead-letters to its own exchange and
// queue (a poisoned event is kept for an operator), and nothing else feeds it.
// (The tests run in cmd/server, hence the relative path.)
func TestDefinitionsBindTheTerminationEvent(t *testing.T) {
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

	assert.Equal(t, "q.billing.invoicing", terminationQueue)
	assert.Equal(t, "ex.domain.order", orderExchange)

	fed := map[string]bool{}
	dead := false
	for _, b := range defs.Bindings {
		if b.Destination == terminationQueue {
			assert.Equal(t, "queue", b.DestinationType)
			fed[b.Source+" : "+b.Key] = true
		}
		dead = dead || (b.Source == terminationQueue+".dlx" && b.Destination == terminationQueue+".dlq" && b.Key == "" && b.DestinationType == "queue")
	}
	assert.Equal(t, map[string]bool{
		"ex.domain.order : evt.order.management.termination.requested": true,
		"ex.domain.order : evt.order.management.completed":             true,
		"ex.domain.order : evt.payment.refunded":                       true,
	}, fed, "the queue is bound to the termination event, to the order completed event (which names the saga that paid for the order) and to the refund notice (a refunded bill payment is taken off its bill at once), and nothing else")
	assert.True(t, dead, "the dead-letter exchange feeds the dead-letter queue")

	queues := map[string]map[string]any{}
	for _, q := range defs.Queues {
		queues[q.Name] = q.Arguments
		if q.Name == terminationQueue || q.Name == terminationQueue+".dlq" {
			assert.True(t, q.Durable, q.Name)
			assert.False(t, q.AutoDelete, q.Name)
		}
	}
	require.Contains(t, queues, terminationQueue)
	assert.Equal(t, terminationQueue+".dlx", queues[terminationQueue]["x-dead-letter-exchange"])
	assert.Contains(t, queues, terminationQueue+".dlq")

	found := map[string]string{}
	for _, e := range defs.Exchanges {
		if e.Name == terminationQueue+".dlx" || e.Name == orderExchange {
			found[e.Name] += e.Type
			assert.True(t, e.Durable, e.Name)
			assert.False(t, e.AutoDelete, e.Name)
		}
	}
	assert.Equal(t, map[string]string{terminationQueue + ".dlx": "fanout", orderExchange: "topic"}, found,
		"both exchanges are declared exactly once")
}

// The broker of the compose stack and of production is provisioned from definitions.json alone (its
// queues are declared passively), so the erasure queue, its dead-letter exchange and queue and the
// binding to evt.customer.deleted must be there before BILLING_INVOICING_ERASURE_QUEUE is set.
func TestDefinitionsBindTheErasureQueue(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "scripts", "rabbitmq", "definitions.json"))
	require.NoError(t, err)
	var defs struct {
		Exchanges []struct {
			Name string `json:"name"`
			Type string `json:"type"`
		} `json:"exchanges"`
		Queues []struct {
			Name      string         `json:"name"`
			Durable   bool           `json:"durable"`
			Arguments map[string]any `json:"arguments"`
		} `json:"queues"`
		Bindings []struct {
			Source      string `json:"source"`
			Destination string `json:"destination"`
			Key         string `json:"routing_key"`
		} `json:"bindings"`
	}
	require.NoError(t, json.Unmarshal(raw, &defs))

	const queue = testErasureQueue
	got := map[string]bool{}
	for _, b := range defs.Bindings {
		got[b.Source+" -> "+b.Destination+" : "+b.Key] = true
	}
	assert.True(t, got["customer.events -> "+queue+" : "+evtCustomerDeleted])
	assert.True(t, got[queue+".dlx -> "+queue+".dlq : "])
	queues := map[string]map[string]any{}
	for _, q := range defs.Queues {
		queues[q.Name] = q.Arguments
		if strings.HasPrefix(q.Name, queue) {
			assert.True(t, q.Durable, q.Name)
		}
	}
	require.Contains(t, queues, queue)
	assert.Equal(t, queue+".dlx", queues[queue]["x-dead-letter-exchange"])
	assert.Contains(t, queues, queue+".dlq")
	types := map[string]string{}
	for _, e := range defs.Exchanges {
		types[e.Name] += e.Type
	}
	assert.Equal(t, "fanout", types[queue+".dlx"], "declared exactly once")
}
