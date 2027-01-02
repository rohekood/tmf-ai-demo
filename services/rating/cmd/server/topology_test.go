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
	"tmf/services/rating/internal/adapter/publisher"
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
	go func() { done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "rating_topology")})) }()

	require.True(t, rec.Await(1, 60*time.Second), "consumers recorded: %v", rec.Queues())
	cancel()
	require.NoError(t, <-done)

	topologytest.AssertConsumes(t, &rec, "q.rating")
}

// The broker of the compose stack and of production is provisioned from definitions.json alone
// (its queues are declared passively), so a binding missing there silently drops every order
// event and no order is ever rated. The queue dead-letters to its own exchange and
// queue (a poisoned event is kept for an operator), and nothing else feeds it.
// (The tests run in cmd/server, hence the relative path.)
func TestDefinitionsBindTheRatingFlow(t *testing.T) {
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

	assert.Equal(t, "q.rating", ratingQueue)
	assert.Equal(t, "ex.domain.order", orderExchange)

	fed := map[string]bool{}
	for _, b := range defs.Bindings {
		if b.Destination == ratingQueue {
			assert.Equal(t, "queue", b.DestinationType)
			fed[b.Source+" : "+b.Key] = true
		}
	}
	assert.Equal(t, map[string]bool{
		"ex.domain.order : evt.order.management.completed": true,
	}, fed, "the queue is bound to the order-completed event and nothing else: only a completed order is rated")

	dead := false
	for _, b := range defs.Bindings {
		dead = dead || (b.Source == "q.rating.dlx" && b.Destination == "q.rating.dlq" && b.Key == "")
	}
	assert.True(t, dead, "the dead-letter exchange feeds the dead-letter queue")

	queues := map[string]map[string]any{}
	for _, q := range defs.Queues {
		queues[q.Name] = q.Arguments
		if q.Name == ratingQueue || q.Name == ratingQueue+".dlq" {
			assert.True(t, q.Durable, q.Name)
			assert.False(t, q.AutoDelete, q.Name)
		}
	}
	require.Contains(t, queues, ratingQueue)
	assert.Equal(t, "q.rating.dlx", queues[ratingQueue]["x-dead-letter-exchange"])
	assert.Contains(t, queues, "q.rating.dlq")

	found := 0
	for _, e := range defs.Exchanges {
		if e.Name == "q.rating.dlx" {
			found++
			assert.Equal(t, "fanout", e.Type)
			assert.True(t, e.Durable)
			assert.False(t, e.AutoDelete)
		}
	}
	assert.Equal(t, 1, found, "the dead-letter exchange is declared exactly once")
}

// The outbox relay publishes evt.billing.charge.created to ex.domain.billing, which must be declared
// (the broker of the compose stack and of production is provisioned from definitions.json alone, and
// publishing to an exchange that does not exist closes the channel). No consumer is built yet, so
// no queue is bound for the key: the broker drops the message, as docs/interfaces/billing.json says.
// The test fails when a binding for the key is added, so the contract and the consumer's own
// topology test are updated with it.
func TestDefinitionsDeclareTheBillingExchangeForTheChargeEvent(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "scripts", "rabbitmq", "definitions.json"))
	require.NoError(t, err)
	var defs struct {
		Exchanges []struct {
			Name       string `json:"name"`
			Type       string `json:"type"`
			Durable    bool   `json:"durable"`
			AutoDelete bool   `json:"auto_delete"`
		} `json:"exchanges"`
		Bindings []struct {
			Source string `json:"source"`
			Key    string `json:"routing_key"`
		} `json:"bindings"`
	}
	require.NoError(t, json.Unmarshal(raw, &defs))

	assert.Equal(t, "ex.domain.billing", publisher.ExchangeBilling)
	assert.Equal(t, "evt.billing.charge.created", publisher.RoutingKeyChargeCreated)
	found := 0
	for _, e := range defs.Exchanges {
		if e.Name == publisher.ExchangeBilling {
			found++
			assert.Equal(t, "topic", e.Type)
			assert.True(t, e.Durable)
			assert.False(t, e.AutoDelete)
		}
	}
	assert.Equal(t, 1, found, "the exchange the relay publishes to is declared exactly once")
	for _, b := range defs.Bindings {
		assert.False(t, b.Source == publisher.ExchangeBilling && b.Key == publisher.RoutingKeyChargeCreated,
			"a consumer of the charge event is bound: update docs/interfaces/billing.json and this test")
	}
}

// The cancel consumer is off unless RATING_ORDER_CANCEL_QUEUE names its queue (the queue must exist
// in the broker first: the apps declare passively), and then it consumes exactly that queue, which
// the definitions bind to the cancelled event.
func TestRun_TheCancelConsumerIsOffByDefaultAndOnWhenTheQueueIsNamed(t *testing.T) {
	var rec topologytest.Recorder
	orig := newConsumerFunc
	newConsumerFunc = rec.NewConsumerWithConnection
	defer func() { newConsumerFunc = orig }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "rating_cancel_topology"), cancelQueueEnv: "q.rating.cancel"}))
	}()

	require.True(t, rec.Await(2, 60*time.Second), "consumers recorded: %v", rec.Queues())
	cancel()
	require.NoError(t, <-done)

	topologytest.AssertConsumes(t, &rec, "q.rating", "q.rating.cancel")
	assert.Contains(t, topologytest.Routes(t, orderExchange, "evt.order.management.cancelled"), "q.rating.cancel")
	assert.NotContains(t, topologytest.Routes(t, orderExchange, "evt.order.management.cancelled"), "q.rating",
		"the completed-order queue never gets a cancel")
	assert.NotContains(t, topologytest.Routes(t, orderExchange, "evt.order.management.completed"), "q.rating.cancel")
}

// Provisioned by definitions.json alone: its own dead-letter exchange and queue, and nothing else
// feeding the queue.
func TestDefinitionsBindTheCancelQueue(t *testing.T) {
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

	fed := map[string]bool{}
	dead := false
	for _, b := range defs.Bindings {
		if b.Destination == "q.rating.cancel" {
			assert.Equal(t, "queue", b.DestinationType)
			fed[b.Source+" : "+b.Key] = true
		}
		dead = dead || (b.Source == "q.rating.cancel.dlx" && b.Destination == "q.rating.cancel.dlq" && b.Key == "")
	}
	assert.Equal(t, map[string]bool{"ex.domain.order : evt.order.management.cancelled": true}, fed)
	assert.True(t, dead, "the dead-letter exchange feeds the dead-letter queue")

	queues := map[string]map[string]any{}
	for _, q := range defs.Queues {
		queues[q.Name] = q.Arguments
		if q.Name == "q.rating.cancel" || q.Name == "q.rating.cancel.dlq" {
			assert.True(t, q.Durable, q.Name)
			assert.False(t, q.AutoDelete, q.Name)
		}
	}
	require.Contains(t, queues, "q.rating.cancel")
	assert.Equal(t, map[string]any{"x-dead-letter-exchange": "q.rating.cancel.dlx"}, queues["q.rating.cancel"])
	assert.Contains(t, queues, "q.rating.cancel.dlq")
	found := 0
	for _, e := range defs.Exchanges {
		if e.Name == "q.rating.cancel.dlx" {
			found++
			assert.Equal(t, "fanout", e.Type)
			assert.True(t, e.Durable)
			assert.False(t, e.AutoDelete)
		}
	}
	assert.Equal(t, 1, found)
}
