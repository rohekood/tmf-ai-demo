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
	go func() { done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "engagement_topology")})) }()

	require.True(t, rec.Await(2, 60*time.Second), "consumers recorded: %v", rec.Queues())
	cancel()
	require.NoError(t, <-done)

	topologytest.AssertConsumes(t, &rec, "q.customer.engagement", "q.customer.engagement.bills")
}

// The broker of the compose stack and of production is provisioned from definitions.json alone
// (its queues are declared passively), so a binding missing there silently drops every order
// event and no order ever notifies or earns points. The queue dead-letters to its own exchange and
// queue (a poisoned event is kept for an operator), and nothing else feeds it.
// (The tests run in cmd/server, hence the relative path.)
func TestDefinitionsBindTheEngagementFlow(t *testing.T) {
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

	assert.Equal(t, "q.customer.engagement", engagementQueue)
	assert.Equal(t, "ex.domain.order", orderExchange)

	fed := map[string]bool{}
	for _, b := range defs.Bindings {
		if b.Destination == engagementQueue {
			assert.Equal(t, "queue", b.DestinationType)
			fed[b.Source+" : "+b.Key] = true
		}
	}
	assert.Equal(t, map[string]bool{
		"ex.domain.order : evt.order.management.created":   true,
		"ex.domain.order : evt.order.management.completed": true,
		"ex.domain.order : evt.order.management.held":      true,
		"ex.domain.order : evt.order.management.cancelled": true,
		"ex.domain.order : evt.order.management.reviewed":  true,
	}, fed, "the queue is bound to the five order events and nothing else")

	dead := false
	for _, b := range defs.Bindings {
		dead = dead || (b.Source == "q.customer.engagement.dlx" && b.Destination == "q.customer.engagement.dlq" && b.Key == "")
	}
	assert.True(t, dead, "the dead-letter exchange feeds the dead-letter queue")

	queues := map[string]map[string]any{}
	for _, q := range defs.Queues {
		queues[q.Name] = q.Arguments
		if q.Name == engagementQueue || q.Name == engagementQueue+".dlq" {
			assert.True(t, q.Durable, q.Name)
			assert.False(t, q.AutoDelete, q.Name)
		}
	}
	require.Contains(t, queues, engagementQueue)
	assert.Equal(t, "q.customer.engagement.dlx", queues[engagementQueue]["x-dead-letter-exchange"])
	assert.Contains(t, queues, "q.customer.engagement.dlq")

	found := 0
	for _, e := range defs.Exchanges {
		if e.Name == "q.customer.engagement.dlx" {
			found++
			assert.Equal(t, "fanout", e.Type)
			assert.True(t, e.Durable)
			assert.False(t, e.AutoDelete)
		}
	}
	assert.Equal(t, 1, found, "the dead-letter exchange is declared exactly once")
}

// The bill queue is provisioned the same way: bound to Billing's exchange for evt.bill.issued only,
// declared there (the publisher's relay publishes to it; a publish to an undeclared exchange fails),
// and dead-lettering to its own exchange and queue.
func TestDefinitionsBindTheBillQueueToBillingsExchange(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "scripts", "rabbitmq", "definitions.json"))
	require.NoError(t, err)
	var defs struct {
		Exchanges []struct {
			Name       string `json:"name"`
			Type       string `json:"type"`
			Durable    bool   `json:"durable"`
			AutoDelete bool   `json:"auto_delete"`
			Internal   bool   `json:"internal"`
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

	assert.Equal(t, "q.customer.engagement.bills", billQueue)
	assert.Equal(t, "ex.domain.billing", billingExchange)

	fed := map[string]bool{}
	for _, b := range defs.Bindings {
		if b.Destination == billQueue {
			assert.Equal(t, "queue", b.DestinationType)
			fed[b.Source+" : "+b.Key] = true
		}
	}
	assert.Equal(t, map[string]bool{"ex.domain.billing : evt.bill.issued": true}, fed, "the queue is bound to the bill event and nothing else")

	exchanges := map[string]string{}
	for _, e := range defs.Exchanges {
		exchanges[e.Name] = e.Type
		if e.Name == billingExchange {
			assert.True(t, e.Durable)
			assert.False(t, e.AutoDelete)
			assert.False(t, e.Internal, "the relay must be able to publish to it")
		}
	}
	assert.Equal(t, "topic", exchanges[billingExchange], "Billing's exchange is declared")
	assert.Equal(t, "fanout", exchanges[billQueue+".dlx"], "the dead-letter exchange is declared")

	dead := false
	for _, b := range defs.Bindings {
		dead = dead || (b.Source == billQueue+".dlx" && b.Destination == billQueue+".dlq" && b.Key == "")
	}
	assert.True(t, dead, "the dead-letter exchange feeds the dead-letter queue")
	queues := map[string]map[string]any{}
	for _, q := range defs.Queues {
		queues[q.Name] = q.Arguments
		if q.Name == billQueue || q.Name == billQueue+".dlq" {
			assert.True(t, q.Durable, q.Name)
			assert.False(t, q.AutoDelete, q.Name)
		}
	}
	require.Contains(t, queues, billQueue)
	assert.Equal(t, billQueue+".dlx", queues[billQueue]["x-dead-letter-exchange"])
	assert.Contains(t, queues, billQueue+".dlq")
}

// With the erasure consumer on, the service also consumes its own erasure queue, which is provisioned
// in scripts/rabbitmq/definitions.json.
func TestRun_ErasureQueueMatchesDefinitions(t *testing.T) {
	var rec topologytest.Recorder
	orig := newConsumerFunc
	newConsumerFunc = rec.NewConsumerWithConnection
	defer func() { newConsumerFunc = orig }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, erasureEnv(map[string]string{"DB_URL": newDatabase(t, "engagement_erasure_topology")}))
	}()

	require.True(t, rec.Await(3, 60*time.Second), "consumers recorded: %v", rec.Queues())
	cancel()
	require.NoError(t, <-done)

	topologytest.AssertConsumes(t, &rec, "q.customer.engagement", "q.customer.engagement.bills", "q.customer-engagement.customer.erasure")
}

// The erasure queue has its own dead-letter exchange and DLQ and is bound to customer.events for
// evt.customer.deleted only (a queue per service, so one service's failure never blocks another's
// erasure); the broker declares queues passively, so all of it must be in definitions.json.
func TestDefinitionsBindTheErasureQueue(t *testing.T) {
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
	const queue = erasureTestQueue

	assert.Equal(t, "customer.events", customerEventsExchange)
	fed := map[string]bool{}
	dead := false
	for _, b := range defs.Bindings {
		if b.Destination == queue {
			assert.Equal(t, "queue", b.DestinationType)
			fed[b.Source+" : "+b.Key] = true
		}
		dead = dead || (b.Source == queue+".dlx" && b.Destination == queue+".dlq" && b.Key == "")
	}
	assert.Equal(t, map[string]bool{"customer.events : evt.customer.deleted": true}, fed)
	assert.True(t, dead, "the dead-letter exchange feeds the dead-letter queue")

	queues := map[string]map[string]any{}
	for _, q := range defs.Queues {
		queues[q.Name] = q.Arguments
		if q.Name == queue || q.Name == queue+".dlq" {
			assert.True(t, q.Durable, q.Name)
			assert.False(t, q.AutoDelete, q.Name)
		}
	}
	require.Contains(t, queues, queue)
	assert.Equal(t, queue+".dlx", queues[queue]["x-dead-letter-exchange"])
	assert.Contains(t, queues, queue+".dlq")

	found := 0
	for _, e := range defs.Exchanges {
		if e.Name == queue+".dlx" {
			found++
			assert.Equal(t, "fanout", e.Type)
			assert.True(t, e.Durable)
			assert.False(t, e.AutoDelete)
		}
	}
	assert.Equal(t, 1, found, "the dead-letter exchange is declared exactly once")
}
