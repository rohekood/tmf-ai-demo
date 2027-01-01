package main

import (
	"context"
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

// erasureTestEnv is testEnv with the development environment, which lets the erasure keys fall
// back to the public development keys.
func erasureTestEnv(k string) string {
	if k == erasure.EnvAppEnv {
		return "test"
	}
	return testEnv(k)
}

func envWithErasure(dbURL, queue string) func(string) string {
	return func(k string) string {
		switch k {
		case "DB_URL":
			return dbURL
		case erasureQueueEnv:
			return queue
		}
		return erasureTestEnv(k)
	}
}

// With the consumer on, the erasure keys are required: without ERASURE_REF_KEY (and outside the
// development environments) the service does not start.
func TestRun_ErasureConsumerRefusesToStartWithoutTheKeys(t *testing.T) {
	env := func(k string) string {
		if k == erasureQueueEnv {
			return "q.order-decomposition.customer.erasure"
		}
		return testEnv(k)
	}

	err := run(context.Background(), env)

	require.ErrorIs(t, err, erasure.ErrKeysMissing)
}

func TestRun_ErasureConsumerFailures(t *testing.T) {
	env := envWithErasure(testDBURL, "q.order-decomposition.customer.erasure")
	t.Run("create the consumer", func(t *testing.T) {
		calls := 0
		orig := newConsumerFunc
		newConsumerFunc = func(_ *amqp.Connection, _, queue string, _ ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			if queue == "q.order-decomposition.customer.erasure" {
				return nil, errors.New("channel refused")
			}
			return fakeConsumer{calls: &calls, failOn: new(int)}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.order-decomposition.customer.erasure")
	})

	t.Run("subscribe", func(t *testing.T) {
		calls, failOn := 0, 6 // two order keys and three catalog keys come first
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return fakeConsumer{calls: &calls, failOn: &failOn}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to subscribe q.order-decomposition.customer.erasure to evt.customer.deleted")
	})
}

// TestRun_ErasesACustomerOnEvtCustomerDeleted drives the real wiring: evt.customer.deleted published
// to customer.events is consumed from the service's own queue, the customer's decomposition is
// anonymised and the confirmation is relayed to privacy.events without the customer's id. A body that
// is not an id is dead-lettered and changes nothing.
func TestRun_ErasesACustomerOnEvtCustomerDeleted(t *testing.T) {
	dbURL := newDatabase(t, "decomposition_erasure")
	queue := "q.order-decomposition.customer.erasure." + uuid.NewString()
	customer, other := uuid.NewString(), uuid.NewString()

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

	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, envWithErasure(dbURL, queue)) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	probePort()

	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, _ := db.DB()
	defer func() { _ = sqlDB.Close() }()
	seed := func(cust string) string {
		order := uuid.NewString()
		require.NoError(t, db.Exec(`INSERT INTO decompositions (id, order_id, saga_id, customer_id, service_order)
			VALUES (?, ?, 's', ?, ?::jsonb)`, uuid.NewString(), order, cust,
			`{"customerId":"`+cust+`","serviceOrderItem":[{"service":{"serviceCharacteristic":[{"name":"SiteID","value":"Addr_55"}]}}]}`).Error)
		return order
	}
	order, otherOrder := seed(customer), seed(other)

	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	erased := func() bool {
		var n int64
		require.NoError(t, db.Table("decompositions").Where("order_id = ? AND customer_id LIKE 'erased-%'", order).Count(&n).Error)
		return n == 1
	}
	// The queue is provisioned by the consumer asynchronously: an event published before it is bound
	// is dropped, so it is republished until the erase shows (the erase is idempotent).
	require.Eventually(t, func() bool {
		_ = pub.Publish(context.Background(), erasureExchange, evtCustomerDeleted, map[string]string{"id": customer})
		time.Sleep(300 * time.Millisecond)
		return erased()
	}, 30*time.Second, 100*time.Millisecond, "the customer was not erased")

	var so string
	require.NoError(t, db.Table("decompositions").Select("service_order::text").Where("order_id = ?", order).Scan(&so).Error)
	assert.NotContains(t, so, "Addr_55")
	assert.NotContains(t, so, customer)
	var otherCustomer string
	require.NoError(t, db.Table("decompositions").Select("customer_id").Where("order_id = ?", otherOrder).Scan(&otherCustomer).Error)
	assert.Equal(t, other, otherCustomer, "another customer is untouched")

	select {
	case msg := <-confirmations:
		assert.NotContains(t, string(msg.Body), customer, "the confirmation carries a ref, never the id")
		assert.Contains(t, string(msg.Body), `"service":"order-decomposition"`)
		assert.Nil(t, msg.Headers[prabbit.HeaderUserID])
	case <-time.After(30 * time.Second):
		t.Fatal("no confirmation on privacy.events")
	}

	// A malformed body is dead-lettered without an erase.
	require.NoError(t, pub.Publish(context.Background(), erasureExchange, evtCustomerDeleted, map[string]any{"id": 42}))
	time.Sleep(time.Second)
	var n int64
	require.NoError(t, db.Table("decompositions").Where("order_id = ? AND customer_id = ?", otherOrder, other).Count(&n).Error)
	assert.EqualValues(t, 1, n)
}

// With no queue configured the consumer is off and the service says so.
func TestRun_ErasureConsumerIsOffWithoutItsQueue(t *testing.T) {
	var mu sync.Mutex
	var rec []string
	queues := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), rec...)
	}
	orig := newConsumerFunc
	newConsumerFunc = func(_ *amqp.Connection, _, queue string, _ ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
		mu.Lock()
		defer mu.Unlock()
		rec = append(rec, queue)
		return fakeConsumer{calls: new(int), failOn: new(int)}, nil
	}
	defer func() { newConsumerFunc = orig }()
	dbURL := newDatabase(t, "decomposition_erasure_off")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, envWithErasure(dbURL, "")) }()
	require.Eventually(t, func() bool { return len(queues()) == 2 }, 30*time.Second, 50*time.Millisecond)
	cancel()
	require.NoError(t, <-done)

	assert.Equal(t, []string{"q.order.decomposition", "q.order.decomposition.catalog"}, queues())
}
