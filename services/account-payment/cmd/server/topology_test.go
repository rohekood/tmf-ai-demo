package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	prabbit "tmf/pkg/rabbitmq"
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
	go func() { done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "topology")})) }()

	require.True(t, rec.Await(1, 60*time.Second), "consumers recorded: %v", rec.Queues())
	cancel()
	require.NoError(t, <-done)

	topologytest.AssertConsumes(t, &rec, "q.account.payment")
}

// The broker of the compose stack and of production is provisioned from definitions.json alone
// (its queues are declared passively), so a binding missing there silently drops every
// event of that key: no customer gets a billing account (created), none is renamed (updated,
// stateChange) or closed (deleted).
// (TestMain runs the tests in the service directory, hence the relative path.)
func TestDefinitionsBindTheCustomerEventFlow(t *testing.T) {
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
		"customer.events -> q.account.payment : evt.customer.created",
		"customer.events -> q.account.payment : evt.customer.updated",
		"customer.events -> q.account.payment : evt.customer.stateChange",
		"customer.events -> q.account.payment : evt.customer.deleted",
		"q.account.payment.dlx -> q.account.payment.dlq : ",
	} {
		assert.True(t, got[want], "definitions.json lacks the binding %s", want)
	}
}

// keyRecorder is a consumer that remembers the routing keys it subscribed to.
type keyRecorder struct {
	mu   sync.Mutex
	keys []string
}

func (k *keyRecorder) Subscribe(key string, _ prabbit.ConsumerHandler) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.keys = append(k.keys, key)
	return nil
}
func (k *keyRecorder) Close() error { return nil }

// Every routing key the service subscribes to must reach q.account.payment from customer.events in
// definitions.json: a subscription without a binding would never receive anything.
func TestRun_EverySubscribedKeyIsBoundInDefinitions(t *testing.T) {
	rec := &keyRecorder{}
	orig := newConsumerFunc
	newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
		return rec, nil
	}
	defer func() { newConsumerFunc = orig }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "keys")})) }()
	require.Eventually(t, func() bool { rec.mu.Lock(); defer rec.mu.Unlock(); return len(rec.keys) >= 4 }, 60*time.Second, 10*time.Millisecond)
	cancel()
	require.NoError(t, <-done)

	rec.mu.Lock()
	defer rec.mu.Unlock()
	assert.ElementsMatch(t, []string{"evt.customer.created", "evt.customer.updated", "evt.customer.stateChange", "evt.customer.deleted"}, rec.keys)
	for _, key := range rec.keys {
		assert.Contains(t, topologytest.Routes(t, "customer.events", key), "q.account.payment", key)
	}
}
