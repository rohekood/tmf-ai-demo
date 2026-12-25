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
// closes the channel and every event would end up FAILED, then DEAD. A publish with no queue
// bound is dropped by the broker without an error (the relay does not publish mandatory), so the
// completion event is bound to q.workforce.completed together with its dead-letter chain, and
// any other consumer adds its queue and binding there and to the list below.
// (TestMain runs the tests in the service directory, hence the relative path.)
func TestDefinitionsDeclareTheEventsExchangeAndTheCompletionQueue(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "scripts", "rabbitmq", "definitions.json"))
	require.NoError(t, err)
	type queue struct {
		Name       string         `json:"name"`
		Durable    bool           `json:"durable"`
		AutoDelete bool           `json:"auto_delete"`
		Arguments  map[string]any `json:"arguments"`
	}
	var defs struct {
		Exchanges []struct {
			Name       string `json:"name"`
			Type       string `json:"type"`
			Durable    bool   `json:"durable"`
			AutoDelete bool   `json:"auto_delete"`
			Internal   bool   `json:"internal"`
		} `json:"exchanges"`
		Queues   []queue `json:"queues"`
		Bindings []struct {
			Source      string `json:"source"`
			Destination string `json:"destination"`
			Key         string `json:"routing_key"`
		} `json:"bindings"`
	}
	require.NoError(t, json.Unmarshal(raw, &defs))

	assert.Equal(t, "ex.domain.workforce", eventsExchange)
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
	assert.Equal(t, map[string]bool{"q.workforce.completed : evt.workorder.completed": true}, bound,
		"a consumer is bound together with its queue: add it to this test")

	queues := map[string]queue{}
	for _, q := range defs.Queues {
		queues[q.Name] = q
	}
	completed, ok := queues["q.workforce.completed"]
	require.True(t, ok, "the completion queue is declared")
	assert.True(t, completed.Durable)
	assert.False(t, completed.AutoDelete)
	assert.Equal(t, "q.workforce.completed.dlx", completed.Arguments["x-dead-letter-exchange"])
	assert.Contains(t, queues, "q.workforce.completed.dlq")
	dlxBound := false
	for _, b := range defs.Bindings {
		dlxBound = dlxBound || (b.Source == "q.workforce.completed.dlx" && b.Destination == "q.workforce.completed.dlq")
	}
	assert.True(t, dlxBound, "the dead-letter exchange feeds the dead-letter queue")
}
