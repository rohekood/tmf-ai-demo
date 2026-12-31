package main

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/erasure"
	prabbit "tmf/pkg/rabbitmq"
)

// erasureEnv is testEnv with the erasure consumer on, on a development key (APP_ENV=test).
func erasureEnv(queue string) func(string) string {
	return func(k string) string {
		switch k {
		case "PRICING_ERASURE_QUEUE":
			return queue
		case "APP_ENV":
			return "test"
		}
		return testEnv(k)
	}
}

// With the erasure consumer on the service refuses to start without its key (outside the development
// environments): a service that consumed the event with the public development key would write a
// tombstone nobody else can check.
func TestRun_ErasureOnWithoutTheKeyDoesNotStart(t *testing.T) {
	err := run(context.Background(), func(k string) string {
		if k == "PRICING_ERASURE_QUEUE" {
			return "q.pricing.customer.erasure"
		}
		return testEnv(k)
	})

	require.ErrorIs(t, err, erasure.ErrKeysMissing)
}

// recordedConsumer is what a consumer was built and subscribed with.
type recordedConsumer struct {
	rec             *recorder
	exchange, queue string
	keys            []string
}

// recorder collects the consumers; the supervisor builds them on its own goroutine.
type recorder struct {
	mu        sync.Mutex
	consumers []*recordedConsumer
}

// snapshot returns a copy of the consumers, each with a copy of its keys.
func (r *recorder) snapshot() []recordedConsumer {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]recordedConsumer, len(r.consumers))
	for i, c := range r.consumers {
		out[i] = recordedConsumer{exchange: c.exchange, queue: c.queue, keys: append([]string(nil), c.keys...)}
	}
	return out
}

// recordConsumers swaps the constructor for one that records the consumers.
func recordConsumers(t *testing.T) *recorder {
	t.Helper()
	r := &recorder{}
	orig := newConsumerFunc
	newConsumerFunc = func(_ *amqp.Connection, exchange, queue string, _ ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		c := &recordedConsumer{rec: r, exchange: exchange, queue: queue}
		r.consumers = append(r.consumers, c)
		return c, nil
	}
	t.Cleanup(func() { newConsumerFunc = orig })
	return r
}

func (c *recordedConsumer) Subscribe(key string, _ prabbit.ConsumerHandler) error {
	c.rec.mu.Lock()
	defer c.rec.mu.Unlock()
	c.keys = append(c.keys, key)
	return nil
}
func (*recordedConsumer) Close() error { return nil }

// The erasure consumer is the service's own queue on customer.events with evt.customer.deleted; the
// queue's name is configuration.
func TestRun_ErasureOnConsumesCustomerDeletedOnItsOwnQueue(t *testing.T) {
	got := recordConsumers(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, erasureEnv("q.pricing.customer.erasure")) }()
	require.Eventually(t, func() bool { return len(got.snapshot()) == 5 }, 60*time.Second, 20*time.Millisecond)
	cancel()
	require.NoError(t, <-done)

	last := got.snapshot()[4]
	assert.Equal(t, "customer.events", last.exchange)
	assert.Equal(t, "q.pricing.customer.erasure", last.queue)
	assert.Equal(t, []string{"evt.customer.deleted"}, last.keys)
	assert.Equal(t, "customer.events", erasureExchange)
	assert.Equal(t, "evt.customer.deleted", evtCustomerDeleted)
	assert.Equal(t, "PRICING_ERASURE_QUEUE", erasureQueueEnv)
}

// With it off (the variable unset) no erasure consumer is built: the queue is not in the broker's
// definitions yet, and the broker declares queues passively in production.
func TestRun_ErasureOffBuildsNoErasureConsumer(t *testing.T) {
	got := recordConsumers(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, testEnv) }()
	require.Eventually(t, func() bool { return len(got.snapshot()) == 4 }, 60*time.Second, 20*time.Millisecond)
	time.Sleep(200 * time.Millisecond)
	cancel()
	require.NoError(t, <-done)

	consumers := got.snapshot()
	assert.Len(t, consumers, 4)
	for _, c := range consumers {
		assert.NotContains(t, c.keys, "evt.customer.deleted")
	}
}

func TestRun_ErasureConsumerFailures(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		n := 0
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			n++
			if n == 5 {
				return nil, errors.New("channel refused")
			}
			return fakeConsumer{calls: new(int), failOn: new(int)}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), erasureEnv("q.pricing.customer.erasure"))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.pricing.customer.erasure")
	})
	t.Run("subscribe", func(t *testing.T) {
		calls, failOn := 0, 8
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return fakeConsumer{calls: &calls, failOn: &failOn}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), erasureEnv("q.pricing.customer.erasure"))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to subscribe q.pricing.customer.erasure to evt.customer.deleted")
	})
}

// TestRun_ErasesACustomerEndToEnd drives the real wiring: a tier replicated from a customer event is
// erased by evt.customer.deleted, a late evt.customer.updated does not bring it back, and the outbox
// relay publishes the confirmation to privacy.events with the customer's ref and not their id.
func TestRun_ErasesACustomerEndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "pricing_erase")
	env := func(k string) string {
		if k == "DB_URL" {
			return dbURL
		}
		return erasureEnv("q.pricing.customer.erasure.e2e." + uuid.NewString())(k)
	}
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()

	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclare(erasure.ConfirmationExchange, "topic", true, false, false, false, nil))
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(q.Name, erasure.ConfirmationRoutingKey, erasure.ConfirmationExchange, false, nil))
	confirmations, err := ch.Consume(q.Name, "", true, true, false, false, nil)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, env) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()

	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	for _, ex := range []string{"tmf.events", "customer.events"} {
		require.NoError(t, pub.DeclareTopicExchange(ex, true, false, false, false))
	}
	customer := uuid.NewString()
	count := func(query string) int64 {
		var n int64
		if db.Raw(query, customer).Scan(&n).Error != nil {
			return -1
		}
		return n
	}
	// The consumers bind asynchronously: republish until the tier shows up.
	require.Eventually(t, func() bool {
		_ = pub.Publish(context.Background(), "tmf.events", "evt.customer.updated", map[string]any{
			"id": customer, "characteristics": []map[string]any{{"name": "tier", "value": "VIP"}}})
		return count("SELECT count(*) FROM customer_tiers WHERE id = ?") == 1
	}, 30*time.Second, 500*time.Millisecond, "the tier was not replicated")

	// customer.events is where Customer Management's deleted event reaches the service's own queue.
	require.Eventually(t, func() bool {
		_ = pub.Publish(context.Background(), "customer.events", "evt.customer.deleted", map[string]any{"id": customer})
		return count("SELECT count(*) FROM customer_tiers WHERE id = ?") == 0
	}, 30*time.Second, 500*time.Millisecond, "the customer was not erased")

	select {
	case d := <-confirmations:
		var c erasure.Confirmation
		require.NoError(t, json.Unmarshal(d.Body, &c))
		assert.Equal(t, "pricing", c.Service)
		assert.Equal(t, erasure.OutcomeErased, c.Outcome)
		assert.NotContains(t, string(d.Body), customer, "the confirmation names the customer by ref only")
		assert.Empty(t, d.Headers[prabbit.HeaderUserID])
	case <-time.After(30 * time.Second):
		t.Fatal("no confirmation was published to privacy.events")
	}

	// A late evt.customer.updated is acknowledged and stores nothing.
	require.NoError(t, pub.Publish(context.Background(), "tmf.events", "evt.customer.updated", map[string]any{
		"id": customer, "updatedAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		"characteristics": []map[string]any{{"name": "tier", "value": "VIP"}}}))
	time.Sleep(2 * time.Second)
	assert.Zero(t, count("SELECT count(*) FROM customer_tiers WHERE id = ?"))
}
