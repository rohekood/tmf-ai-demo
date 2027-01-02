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
	go func() { done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "ordering_topology")})) }()

	require.True(t, rec.Await(6, 60*time.Second), "consumers recorded: %v", rec.Queues())
	cancel()
	require.NoError(t, <-done)

	topologytest.AssertConsumes(t, &rec, "q.service.ordering", "q.service.ordering.resource", "q.service.ordering.activation", "q.service.ordering.cancel", "q.service.ordering.assurance", "q.service-ordering.customer.erasure")
	// The resolved tickets of Assurance (ex.domain.assurance) feed this queue, with its dead-letter chain.
	topologytest.AssertDefinitions(t, "q.service.ordering.assurance")
	assert.Contains(t, topologytest.Routes(t, "ex.domain.assurance", "evt.troubleticket.resolved"), "q.service.ordering.assurance")
	// The customer's deletion feeds the service's own erasure queue, with its dead-letter chain.
	topologytest.AssertDefinitions(t, "q.service-ordering.customer.erasure")
	assert.Contains(t, topologytest.Routes(t, "customer.events", "evt.customer.deleted"), "q.service-ordering.customer.erasure")
}

// The broker of the compose stack and of production is provisioned from definitions.json alone
// (its queues are declared passively), so a binding missing there silently drops the command
// and no service order is ever created. The queue dead-letters to its own exchange and
// queue (a poisoned event is kept for an operator), and nothing else feeds it.
// (The tests run in cmd/server, hence the relative path.)
func TestDefinitionsBindTheOrderingFlow(t *testing.T) {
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

	assert.Equal(t, "q.service.ordering", orderingQueue)
	assert.Equal(t, "ex.domain.service", serviceExchange)

	fed := map[string]bool{}
	for _, b := range defs.Bindings {
		if b.Destination == orderingQueue {
			assert.Equal(t, "queue", b.DestinationType)
			fed[b.Source+" : "+b.Key] = true
		}
	}
	assert.Equal(t, map[string]bool{
		"ex.domain.service : cmd.service.order.create": true,
	}, fed, "the queue is bound to the create command and nothing else")

	dead := false
	for _, b := range defs.Bindings {
		dead = dead || (b.Source == "q.service.ordering.dlx" && b.Destination == "q.service.ordering.dlq" && b.Key == "")
	}
	assert.True(t, dead, "the dead-letter exchange feeds the dead-letter queue")

	queues := map[string]map[string]any{}
	for _, q := range defs.Queues {
		queues[q.Name] = q.Arguments
		if q.Name == orderingQueue || q.Name == orderingQueue+".dlq" {
			assert.True(t, q.Durable, q.Name)
			assert.False(t, q.AutoDelete, q.Name)
		}
	}
	require.Contains(t, queues, orderingQueue)
	assert.Equal(t, "q.service.ordering.dlx", queues[orderingQueue]["x-dead-letter-exchange"])
	assert.Contains(t, queues, "q.service.ordering.dlq")

	found := map[string]string{}
	for _, e := range defs.Exchanges {
		if e.Name == "q.service.ordering.dlx" || e.Name == serviceExchange {
			found[e.Name] += e.Type
			assert.True(t, e.Durable, e.Name)
			assert.False(t, e.AutoDelete, e.Name)
		}
	}
	assert.Equal(t, map[string]string{"q.service.ordering.dlx": "fanout", serviceExchange: "topic"}, found,
		"both exchanges are declared exactly once")
}

// The answers of Resource Allocation arrive on a queue of their own, bound to the two events this
// service acts on and nothing else; like the ordering queue it dead-letters to its own exchange
// and queue, and the commands it sends are routed by Resource Allocation's queue (the service
// publishes them mandatory, so an unbound key is retried, not dropped).
func TestDefinitionsBindTheResourceAnswers(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "scripts", "rabbitmq", "definitions.json"))
	require.NoError(t, err)
	var defs struct {
		Exchanges []struct{ Name, Type string } `json:"exchanges"`
		Queues    []struct {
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

	assert.Equal(t, "q.service.ordering.resource", resourceAnswerQueue)
	assert.Equal(t, "ex.domain.resource", resourceExchange)
	fed := map[string]bool{}
	var commandKeys []string
	for _, b := range defs.Bindings {
		if b.Destination == resourceAnswerQueue {
			fed[b.Source+" : "+b.Key] = true
		}
		if b.Source == resourceExchange && b.Destination == "q.resource.allocation" {
			commandKeys = append(commandKeys, b.Key)
		}
	}
	assert.Equal(t, map[string]bool{
		"ex.domain.resource : evt.resource.order.completed": true,
		"ex.domain.resource : evt.resource.order.failed":    true,
	}, fed)
	assert.ElementsMatch(t, []string{"cmd.resource.order.create", "cmd.resource.order.cancel"}, commandKeys,
		"every command this service sends is bound to Resource Allocation's queue")
	for _, k := range commandKeys {
		assert.True(t, strings.HasPrefix(k, resourceCommandPrefix), k)
	}

	var dead bool
	for _, b := range defs.Bindings {
		dead = dead || (b.Source == resourceAnswerQueue+".dlx" && b.Destination == resourceAnswerQueue+".dlq" && b.Key == "")
	}
	assert.True(t, dead, "the dead-letter exchange feeds the dead-letter queue")
	queues := map[string]map[string]any{}
	for _, q := range defs.Queues {
		queues[q.Name] = q.Arguments
		if q.Name == resourceAnswerQueue {
			assert.True(t, q.Durable)
		}
	}
	require.Contains(t, queues, resourceAnswerQueue)
	assert.Equal(t, resourceAnswerQueue+".dlx", queues[resourceAnswerQueue]["x-dead-letter-exchange"])
	assert.Contains(t, queues, resourceAnswerQueue+".dlq")
	var dlx string
	for _, e := range defs.Exchanges {
		if e.Name == resourceAnswerQueue+".dlx" {
			dlx += e.Type
		}
	}
	assert.Equal(t, "fanout", dlx)
}

// The product order's cancel arrives on a queue of its own, bound to the one event this service
// acts on and nothing else, on the order exchange it is published to; like the others it
// dead-letters to its own exchange and queue (a malformed event is kept for an operator).
func TestDefinitionsBindTheProductOrderCancel(t *testing.T) {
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

	assert.Equal(t, "q.service.ordering.cancel", cancelQueue)
	assert.Equal(t, "ex.domain.order", orderExchange)
	fed := map[string]bool{}
	dead := false
	for _, b := range defs.Bindings {
		if b.Destination == cancelQueue {
			assert.Equal(t, "queue", b.DestinationType)
			fed[b.Source+" : "+b.Key] = true
		}
		dead = dead || (b.Source == cancelQueue+".dlx" && b.Destination == cancelQueue+".dlq" && b.Key == "" && b.DestinationType == "queue")
	}
	assert.Equal(t, map[string]bool{"ex.domain.order : evt.order.management.cancelled": true}, fed)
	assert.True(t, dead, "the dead-letter exchange feeds the dead-letter queue")

	queues := map[string]map[string]any{}
	for _, q := range defs.Queues {
		queues[q.Name] = q.Arguments
		if q.Name == cancelQueue || q.Name == cancelQueue+".dlq" {
			assert.True(t, q.Durable, q.Name)
			assert.False(t, q.AutoDelete, q.Name)
		}
	}
	require.Contains(t, queues, cancelQueue)
	assert.Equal(t, cancelQueue+".dlx", queues[cancelQueue]["x-dead-letter-exchange"])
	assert.Contains(t, queues, cancelQueue+".dlq")

	found := map[string]string{}
	for _, e := range defs.Exchanges {
		if e.Name == cancelQueue+".dlx" || e.Name == orderExchange {
			found[e.Name] += e.Type
			assert.True(t, e.Durable, e.Name)
			assert.False(t, e.AutoDelete, e.Name)
		}
	}
	assert.Equal(t, map[string]string{cancelQueue + ".dlx": "fanout", orderExchange: "topic"}, found,
		"both exchanges are declared exactly once")
}

// The results of Service Activation arrive on a queue of their own, bound to the two events this
// service acts on and nothing else, on the service exchange they are published to; like the others
// it dead-letters to its own exchange and queue. The command this service sends is bound to Service
// Activation's queue (published mandatory, so an unbound key is retried, not dropped).
func TestDefinitionsBindTheActivationResults(t *testing.T) {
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

	assert.Equal(t, "q.service.ordering.activation", activationResultQueue)
	fed := map[string]bool{}
	var commandKeys []string
	dead := false
	for _, b := range defs.Bindings {
		if b.Destination == activationResultQueue {
			assert.Equal(t, "queue", b.DestinationType)
			fed[b.Source+" : "+b.Key] = true
		}
		if b.Source == serviceExchange && b.Destination == "q.service.activation" {
			commandKeys = append(commandKeys, b.Key)
		}
		dead = dead || (b.Source == activationResultQueue+".dlx" && b.Destination == activationResultQueue+".dlq" && b.Key == "" && b.DestinationType == "queue")
	}
	assert.Equal(t, map[string]bool{
		"ex.domain.service : evt.service.activation.completed":   true,
		"ex.domain.service : evt.service.activation.failed":      true,
		"ex.domain.service : evt.service.deactivation.completed": true,
		"ex.domain.service : evt.service.deactivation.failed":    true,
	}, fed, "bound to the activation and deactivation results and nothing else")
	assert.Equal(t, []string{"cmd.service.activation.create", "cmd.service.deactivation.create"}, commandKeys,
		"the commands this service sends are bound to Service Activation's queue")
	for _, k := range commandKeys {
		// The relay publishes every key but the resource commands to the service exchange.
		assert.True(t, strings.HasPrefix(k, activationCommandPrefix) || strings.HasPrefix(k, "cmd.service.deactivation."), k)
	}
	assert.True(t, dead, "the dead-letter exchange feeds the dead-letter queue")

	queues := map[string]map[string]any{}
	for _, q := range defs.Queues {
		queues[q.Name] = q.Arguments
		if q.Name == activationResultQueue || q.Name == activationResultQueue+".dlq" {
			assert.True(t, q.Durable, q.Name)
			assert.False(t, q.AutoDelete, q.Name)
		}
	}
	require.Contains(t, queues, activationResultQueue)
	assert.Equal(t, activationResultQueue+".dlx", queues[activationResultQueue]["x-dead-letter-exchange"])
	assert.Contains(t, queues, activationResultQueue+".dlq")

	found := map[string]string{}
	for _, e := range defs.Exchanges {
		if e.Name == activationResultQueue+".dlx" {
			found[e.Name] += e.Type
			assert.True(t, e.Durable, e.Name)
			assert.False(t, e.AutoDelete, e.Name)
		}
	}
	assert.Equal(t, map[string]string{activationResultQueue + ".dlx": "fanout"}, found, "declared exactly once")
}

// The resolved tickets of Assurance arrive on a queue of their own, bound to evt.troubleticket.resolved
// and nothing else on ex.domain.assurance (the created and sla.breached events have no use here); like
// the others it dead-letters to its own exchange and queue, so an event that can never be processed is kept.
func TestDefinitionsBindTheResolvedTickets(t *testing.T) {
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

	assert.Equal(t, "q.service.ordering.assurance", assuranceQueue)
	assert.Equal(t, "ex.domain.assurance", assuranceExchange)
	fed := map[string]bool{}
	dead := false
	for _, b := range defs.Bindings {
		if b.Destination == assuranceQueue {
			assert.Equal(t, "queue", b.DestinationType)
			fed[b.Source+" : "+b.Key] = true
		}
		dead = dead || (b.Source == assuranceQueue+".dlx" && b.Destination == assuranceQueue+".dlq" && b.Key == "" && b.DestinationType == "queue")
	}
	assert.Equal(t, map[string]bool{"ex.domain.assurance : evt.troubleticket.resolved": true}, fed)
	assert.True(t, dead, "the dead-letter exchange feeds the dead-letter queue")

	queues := map[string]map[string]any{}
	for _, q := range defs.Queues {
		queues[q.Name] = q.Arguments
		if q.Name == assuranceQueue || q.Name == assuranceQueue+".dlq" {
			assert.True(t, q.Durable, q.Name)
			assert.False(t, q.AutoDelete, q.Name)
		}
	}
	require.Contains(t, queues, assuranceQueue)
	assert.Equal(t, assuranceQueue+".dlx", queues[assuranceQueue]["x-dead-letter-exchange"])
	assert.Contains(t, queues, assuranceQueue+".dlq")

	found := map[string]string{}
	for _, e := range defs.Exchanges {
		if e.Name == assuranceQueue+".dlx" || e.Name == assuranceExchange {
			found[e.Name] += e.Type
			assert.True(t, e.Durable, e.Name)
			assert.False(t, e.AutoDelete, e.Name)
		}
	}
	assert.Equal(t, map[string]string{assuranceQueue + ".dlx": "fanout", assuranceExchange: "topic"}, found,
		"both exchanges are declared exactly once")
}

// With SERVICE_ORDERING_INSTALLATION_QUEUE set the service also consumes the installation visit of
// Order Management from its own provisioned queue; without it that consumer is off (the test above
// counts six).
func TestRun_InstallationQueueMatchesDefinitionsWhenEnabled(t *testing.T) {
	var rec topologytest.Recorder
	orig := newConsumerFunc
	newConsumerFunc = rec.NewConsumerWithConnection
	defer func() { newConsumerFunc = orig }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "ordering_topology_install"),
			"SERVICE_ORDERING_INSTALLATION_QUEUE": "q.service.ordering.installation"}))
	}()

	require.True(t, rec.Await(7, 60*time.Second), "consumers recorded: %v", rec.Queues())
	cancel()
	require.NoError(t, <-done)

	topologytest.AssertConsumes(t, &rec, "q.service.ordering", "q.service.ordering.resource", "q.service.ordering.activation", "q.service.ordering.cancel",
		"q.service.ordering.assurance", "q.service-ordering.customer.erasure", "q.service.ordering.installation")
	topologytest.AssertDefinitions(t, "q.service.ordering.installation")
	assert.Contains(t, topologytest.Routes(t, "ex.domain.order", "evt.order.management.installation.completed"), "q.service.ordering.installation")
	// Exactly that one key feeds the queue.
	for _, key := range []string{"evt.order.management.cancelled", "evt.order.management.completed"} {
		assert.NotContains(t, topologytest.Routes(t, "ex.domain.order", key), "q.service.ordering.installation", key)
	}
}
