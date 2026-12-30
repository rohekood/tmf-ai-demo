package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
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

	require.True(t, rec.Await(2, 60*time.Second), "consumers recorded: %v", rec.Queues())
	cancel()
	require.NoError(t, <-done)

	topologytest.AssertConsumes(t, &rec, "q.account.payment", "q.account.payment.saga")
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
		"ex.domain.order -> q.account.payment.saga : cmd.payment.transaction.authorize",
		"ex.domain.order -> q.account.payment.saga : cmd.payment.void",
		"ex.domain.order -> q.account.payment.saga : evt.order.management.cancelled",
		"q.account.payment.saga.dlx -> q.account.payment.saga.dlq : ",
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

func (k *keyRecorder) got() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.keys)
}

// Every routing key the service subscribes to must reach its queue from its exchange in
// definitions.json: a subscription without a binding would never receive anything.
func TestRun_EverySubscribedKeyIsBoundInDefinitions(t *testing.T) {
	recs := map[string]*keyRecorder{}
	var mu sync.Mutex
	orig := newConsumerFunc
	newConsumerFunc = func(_ *amqp.Connection, exchange, queue string, _ ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
		mu.Lock()
		defer mu.Unlock()
		rec := &keyRecorder{}
		recs[exchange+"|"+queue] = rec
		return rec, nil
	}
	defer func() { newConsumerFunc = orig }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "keys")})) }()
	keysOf := func(name string) []string {
		mu.Lock()
		defer mu.Unlock()
		if rec := recs[name]; rec != nil {
			return rec.got()
		}
		return nil
	}
	require.Eventually(t, func() bool {
		return len(keysOf("customer.events|q.account.payment")) >= 4 && len(keysOf("ex.domain.order|q.account.payment.saga")) >= 3
	}, 60*time.Second, 10*time.Millisecond)
	cancel()
	require.NoError(t, <-done)

	customerKeys := keysOf("customer.events|q.account.payment")
	assert.ElementsMatch(t, []string{"evt.customer.created", "evt.customer.updated", "evt.customer.stateChange", "evt.customer.deleted"}, customerKeys)
	for _, key := range customerKeys {
		assert.Contains(t, topologytest.Routes(t, "customer.events", key), "q.account.payment", key)
	}
	sagaKeys := keysOf("ex.domain.order|q.account.payment.saga")
	assert.ElementsMatch(t, []string{"cmd.payment.transaction.authorize", "cmd.payment.void", "evt.order.management.cancelled"}, sagaKeys)
	for _, key := range sagaKeys {
		// q.pocv.saga's # binding also receives the commands (and discards them).
		routes := topologytest.Routes(t, "ex.domain.order", key)
		assert.Contains(t, routes, "q.account.payment.saga", key)
		assert.NotContains(t, routes, "q.mock.billing", key, "the stand-in must not answer next to this service")
	}
}

// With SAGA_PAYMENT_CONSUMER=false the service consumes customer events only: no saga queue. The
// publisher is still made: the operator's refund announces itself with it.
func TestRun_SagaPaymentConsumerCanBeSwitchedOff(t *testing.T) {
	var rec topologytest.Recorder
	orig, origPub := newConsumerFunc, newPublisher
	newConsumerFunc = rec.NewConsumerWithConnection
	published := false
	newPublisher = func(url string) (prabbit.Publisher, error) {
		published = true
		return origPub(url)
	}
	defer func() { newConsumerFunc, newPublisher = orig, origPub }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "nosaga"), "SAGA_PAYMENT_CONSUMER": "false"}))
	}()
	require.True(t, rec.Await(1, 60*time.Second), "consumers recorded: %v", rec.Queues())
	cancel()
	require.NoError(t, <-done)
	assert.Equal(t, []string{"q.account.payment"}, rec.Queues())
	assert.True(t, published, "the refund notice needs the publisher whether or not the saga consumer is on")
}
