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
// queues it consumes must be the expected ones and be provisioned in scripts/rabbitmq/definitions.json.
func TestRun_ConsumedQueuesMatchDefinitions(t *testing.T) {
	var rec topologytest.Recorder
	orig := newConsumerFunc
	newConsumerFunc = rec.NewConsumerWithConnection
	defer func() { newConsumerFunc = orig }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "assurance_topology")})) }()

	require.True(t, rec.Await(3, 60*time.Second), "consumers recorded: %v", rec.Queues())
	cancel()
	require.NoError(t, <-done)

	topologytest.AssertConsumes(t, &rec, "q.assurance.service", "q.assurance.order", "q.assurance.order.sla")
}

// With ASSURANCE_ERASURE_QUEUE set the service also consumes its own erasure queue,
// q.assurance.customer.erasure, which scripts/rabbitmq/definitions.json provisions (the chart, compose and
// gitops set the variable later: services/assurance/docs/ARCHITECTURE.md, "GDPR erasure").
func TestRun_ConsumesItsErasureQueueWhenConfigured(t *testing.T) {
	var rec topologytest.Recorder
	orig := newConsumerFunc
	newConsumerFunc = rec.NewConsumerWithConnection
	defer func() { newConsumerFunc = orig }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, erasureEnv(newDatabase(t, "assurance_topology_erasure"), "q.assurance.customer.erasure", true))
	}()

	require.True(t, rec.Await(4, 60*time.Second), "consumers recorded: %v", rec.Queues())
	cancel()
	require.NoError(t, <-done)

	topologytest.AssertConsumes(t, &rec, "q.assurance.service", "q.assurance.order", "q.assurance.order.sla", "q.assurance.customer.erasure")
}

type definitions struct {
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

func loadDefinitions(t *testing.T) definitions {
	t.Helper()
	// The tests run in cmd/server, hence the relative path.
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "scripts", "rabbitmq", "definitions.json"))
	require.NoError(t, err)
	var defs definitions
	require.NoError(t, json.Unmarshal(raw, &defs))
	return defs
}

// The broker of the compose stack and of production is provisioned from definitions.json alone (its
// queues are declared passively), so a binding missing there silently drops the event and no ticket
// is ever opened. Each queue is fed by exactly the one event it handles, dead-letters to its own
// exchange and queue (a poisoned event is kept for an operator), and nothing else feeds it.
func TestDefinitionsBindTheAssuranceFlow(t *testing.T) {
	defs := loadDefinitions(t)

	assert.Equal(t, "q.assurance.service", serviceQueue)
	assert.Equal(t, "q.assurance.order", orderQueue)
	assert.Equal(t, "q.assurance.order.sla", orderSLAQueue)
	for queue, want := range map[string]map[string]bool{
		serviceQueue: {"ex.domain.service : evt.service.order.state.changed": true},
		orderQueue:   {"ex.domain.order : evt.order.management.held": true},
		orderSLAQueue: {
			"ex.domain.order : evt.order.management.created":            true,
			"ex.domain.order : evt.order.management.reviewed":           true,
			"ex.domain.order : evt.order.management.fulfilment.changed": true,
			"ex.domain.order : evt.order.management.cancelled":          true,
		},
	} {
		fed := map[string]bool{}
		for _, b := range defs.Bindings {
			if b.Destination == queue {
				assert.Equal(t, "queue", b.DestinationType)
				fed[b.Source+" : "+b.Key] = true
			}
		}
		assert.Equal(t, want, fed, "%s is bound to its event and nothing else", queue)

		dead := false
		for _, b := range defs.Bindings {
			dead = dead || (b.Source == queue+".dlx" && b.Destination == queue+".dlq" && b.Key == "")
		}
		assert.True(t, dead, "%s: the dead-letter exchange feeds the dead-letter queue", queue)

		args := map[string]map[string]any{}
		for _, q := range defs.Queues {
			args[q.Name] = q.Arguments
			if q.Name == queue || q.Name == queue+".dlq" {
				assert.True(t, q.Durable, q.Name)
				assert.False(t, q.AutoDelete, q.Name)
			}
		}
		require.Contains(t, args, queue)
		assert.Equal(t, queue+".dlx", args[queue]["x-dead-letter-exchange"])
		assert.Contains(t, args, queue+".dlq")
	}

	found := map[string]string{}
	for _, e := range defs.Exchanges {
		switch e.Name {
		case serviceQueue + ".dlx", orderQueue + ".dlx", orderSLAQueue + ".dlx", "q.assurance.customer.erasure.dlx", serviceExchange, orderExchange, assuranceExchange:
			found[e.Name] += e.Type
			assert.True(t, e.Durable, e.Name)
			assert.False(t, e.AutoDelete, e.Name)
			assert.False(t, e.Internal, e.Name)
		}
	}
	assert.Equal(t, map[string]string{
		"q.assurance.service.dlx": "fanout", "q.assurance.order.dlx": "fanout", "q.assurance.order.sla.dlx": "fanout",
		"q.assurance.customer.erasure.dlx": "fanout", serviceExchange: "topic", orderExchange: "topic", assuranceExchange: "topic",
	}, found, "every exchange is declared exactly once")
}

// The relay publishes the ticket events to ex.domain.assurance without a mandatory flag, so an event
// nobody consumes is dropped by the broker: a consumer binds its own queue there together with its
// queue definition. Today that is Order Management's q.order.management.assurance (the resolved
// credit review ticket of a held order decides the review) and Service Ordering's
// q.service.ordering.assurance (the resolved fallout ticket of a failed service order retries it),
// each bound to evt.troubleticket.resolved only; the created and sla.breached events have no
// consumer, and a new consumer is added here.
// The erasure queue is fed by evt.customer.deleted of customer.events and nothing else, and dead-letters
// to its own exchange and queue, like every service's (docs/architecture/PERSONAL_DATA.md 4.3).
func TestDefinitionsBindTheErasureQueue(t *testing.T) {
	defs := loadDefinitions(t)
	const queue = "q.assurance.customer.erasure"
	fed := map[string]bool{}
	for _, b := range defs.Bindings {
		if b.Destination == queue {
			fed[b.Source+" : "+b.Key] = true
		}
		if b.Source == queue+".dlx" {
			assert.Equal(t, queue+".dlq", b.Destination)
		}
	}
	assert.Equal(t, map[string]bool{"customer.events : evt.customer.deleted": true}, fed)
	args := map[string]map[string]any{}
	for _, q := range defs.Queues {
		args[q.Name] = q.Arguments
	}
	assert.Equal(t, queue+".dlx", args[queue]["x-dead-letter-exchange"])
	assert.Contains(t, args, queue+".dlq")
}

func TestDefinitionsBindTheTicketEventsToTheirConsumersOnly(t *testing.T) {
	fed := map[string]bool{}
	for _, b := range loadDefinitions(t).Bindings {
		if b.Source == assuranceExchange {
			fed[b.Destination+" : "+b.Key] = true
		}
	}
	assert.Equal(t, map[string]bool{
		"q.order.management.assurance : evt.troubleticket.resolved": true,
		"q.service.ordering.assurance : evt.troubleticket.resolved": true,
	}, fed,
		"a consumer of the ticket events is bound to %s: add it to this test", assuranceExchange)
}
