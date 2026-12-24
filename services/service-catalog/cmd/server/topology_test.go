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
// closes the channel and every event would end up FAILED, then DEAD. No queue is bound to it
// (nothing consumes these events yet): a publish with no queue bound is dropped by the broker
// without an error, which is why the relay does not publish mandatory, and the day a consumer
// needs the events its queue and binding are added there.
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
			Source string `json:"source"`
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
	for _, b := range defs.Bindings {
		assert.NotEqual(t, eventsExchange, b.Source, "no consumer is bound yet: add the binding together with its consumer and update this test")
	}
}
