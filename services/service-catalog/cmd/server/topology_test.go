package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The broker of the compose stack and of production is provisioned from definitions.json alone,
// so the exchange the relay publishes to must be declared there. Publishing to a missing exchange
// closes the channel and every event would end up FAILED, then DEAD. The only queue bound to the
// specification events is order decomposition's catalog replica queue: a publish with no queue
// bound is dropped by the broker without an error, which is why the relay does not publish
// mandatory, and any other consumer adds its queue and binding there and to the list below.
// (TestMain runs the tests in the service directory, hence the relative path.)
func TestDefinitionsDeclareTheEventsExchange(t *testing.T) {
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
		Bindings []struct {
			Source      string `json:"source"`
			Destination string `json:"destination"`
			Key         string `json:"routing_key"`
		} `json:"bindings"`
	}
	require.NoError(t, json.Unmarshal(raw, &defs))

	assert.Equal(t, "ex.domain.service", eventsExchange)
	found := 0
	for _, e := range defs.Exchanges {
		if e.Name == eventsExchange {
			found++
			assert.Equal(t, "topic", e.Type)
			assert.True(t, e.Durable)
			assert.False(t, e.AutoDelete)
			assert.False(t, e.Internal, "the relay must be able to publish to it")
		}
	}
	assert.Equal(t, 1, found, "definitions.json must declare %s exactly once", eventsExchange)
	bound := map[string]bool{}
	for _, b := range defs.Bindings {
		if b.Source == eventsExchange {
			bound[b.Destination+" : "+b.Key] = true
		}
	}
	// Service Ordering Management binds the command cmd.service.order.create to its queue and the
	// results of Service Activation (activation and deactivation) to its activation queue, Service
	// Activation binds cmd.service.activation.create and cmd.service.deactivation.create to its queue, and Order Management, Assurance and Service
	// Inventory bind the service order state to their queues, and Resource Inventory binds the
	// completed activation to its activation queue.
	assert.Equal(t, map[string]bool{
		"q.order.decomposition.catalog : evt.service.specification.created":    true,
		"q.order.decomposition.catalog : evt.service.specification.updated":    true,
		"q.order.decomposition.catalog : evt.service.specification.deleted":    true,
		"q.service.ordering : cmd.service.order.create":                        true,
		"q.service.activation : cmd.service.activation.create":                 true,
		"q.service.activation : cmd.service.deactivation.create":               true,
		"q.service.ordering.activation : evt.service.activation.completed":     true,
		"q.service.ordering.activation : evt.service.activation.failed":        true,
		"q.service.ordering.activation : evt.service.deactivation.completed":   true,
		"q.service.ordering.activation : evt.service.deactivation.failed":      true,
		"q.resource.inventory.activation : evt.service.activation.completed":   true,
		"q.order.management.fulfilment : evt.service.order.state.changed":      true,
		"q.assurance.service : evt.service.order.state.changed":                true,
		"q.service.inventory : evt.service.order.state.changed":                true,
		"q.assurance.service.alert : evt.service.order.jeopardy.alert.created": true,
	}, bound, "a consumer is bound together with its queue: add it to this test")
}
