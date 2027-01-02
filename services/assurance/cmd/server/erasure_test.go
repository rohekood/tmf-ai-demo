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

// erasureEnv is testEnv with the queue of the consumer set and the development environment, which
// lets the erasure keys fall back to the public development keys.
func erasureEnv(dbURL, queue string, dev bool) func(string) string {
	return func(k string) string {
		switch k {
		case "DB_URL":
			return dbURL
		case erasureQueueEnv:
			return queue
		case erasure.EnvAppEnv:
			if dev {
				return "test"
			}
		}
		return testEnv(k)
	}
}

// With the consumer on, the erasure keys are required: without ERASURE_REF_KEY (and outside the
// development environments) the service does not start.
func TestRun_ErasureConsumerRefusesToStartWithoutTheKeys(t *testing.T) {
	err := run(context.Background(), erasureEnv(newDatabase(t, "assurance_erasure_keys"), "q.assurance.customer.erasure", false))

	require.ErrorIs(t, err, erasure.ErrKeysMissing)
}

// With no queue configured the consumer is off and the service says so: the queue is not consumed.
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
		calls, failOn, closed := 0, 0, 0
		return stubConsumer{calls: &calls, failOn: &failOn, closed: &closed}, nil
	}
	defer func() { newConsumerFunc = orig }()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, erasureEnv(newDatabase(t, "assurance_erasure_off"), "", true)) }()
	require.Eventually(t, func() bool { return len(queues()) == 3 }, 30*time.Second, 50*time.Millisecond)
	cancel()
	require.NoError(t, <-done)

	assert.Equal(t, []string{serviceQueue, orderQueue, orderSLAQueue}, queues())
}

func TestRun_ErasureConsumerFailures(t *testing.T) {
	const queue = "q.assurance.customer.erasure"
	t.Run("create the consumer closes the others", func(t *testing.T) {
		calls, failOn, closed := 0, 0, 0
		orig := newConsumerFunc
		newConsumerFunc = func(_ *amqp.Connection, _, q string, _ ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			if q == queue {
				return nil, errors.New("channel refused")
			}
			return stubConsumer{calls: &calls, failOn: &failOn, closed: &closed}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), erasureEnv(newDatabase(t, "assurance_erasure_create"), queue, true))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer "+queue)
		assert.Equal(t, 3, closed)
	})
	t.Run("subscribe", func(t *testing.T) {
		calls, closed := 0, 0
		failOn := 7 // the service's six keys come first
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return stubConsumer{calls: &calls, failOn: &failOn, closed: &closed}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), erasureEnv(newDatabase(t, "assurance_erasure_subscribe"), queue, true))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to subscribe "+queue+" to evt.customer.deleted")
		assert.Equal(t, 4, closed)
	})
}

// TestRun_ErasesACustomerOnEvtCustomerDeleted drives the real wiring: evt.customer.deleted published
// to customer.events is consumed from the service's own queue, the customer's tickets lose their free
// text and link, the confirmation is relayed to privacy.events without the customer's id, and a held
// order of the erased customer that arrives afterwards opens its ticket anonymised. A body that is
// not an id is dead-lettered and changes nothing.
func TestRun_ErasesACustomerOnEvtCustomerDeleted(t *testing.T) {
	purgeSharedQueues(t)
	dbURL := newDatabase(t, "assurance_erasure")
	queue := "q.assurance.customer.erasure." + uuid.NewString()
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
	go func() { done <- run(ctx, erasureEnv(dbURL, queue, true)) }()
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
		id := uuid.NewString()
		require.NoError(t, db.Exec(`INSERT INTO trouble_tickets (id, name, description, severity, ticket_type, source, status, customer_id)
			VALUES (?, 'Call Jane Doe', '12 Main Street', 'minor', 'general', 'manual', 'acknowledged', ?)`, id, cust).Error)
		return id
	}
	mine, others := seed(customer), seed(other)

	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	ticketOf := func(id string) (name, cust string) {
		var row struct{ Name, CustomerID string }
		require.NoError(t, db.Table("trouble_tickets").Select("name, customer_id").Where("id = ?", id).Scan(&row).Error)
		return row.Name, row.CustomerID
	}
	// The queue is provisioned by the consumer asynchronously: an event published before it is bound
	// is dropped, so it is republished until the erase shows (the erase is idempotent).
	require.Eventually(t, func() bool {
		_ = pub.Publish(context.Background(), erasureExchange, evtCustomerDeleted, map[string]string{"id": customer})
		time.Sleep(300 * time.Millisecond)
		name, cust := ticketOf(mine)
		return name == "" && cust != customer
	}, 30*time.Second, 100*time.Millisecond, "the customer was not erased")

	name, cust := ticketOf(others)
	assert.Equal(t, "Call Jane Doe", name, "another customer is untouched")
	assert.Equal(t, other, cust)

	select {
	case msg := <-confirmations:
		assert.NotContains(t, string(msg.Body), customer, "the confirmation carries a ref, never the id")
		assert.Contains(t, string(msg.Body), `"service":"assurance"`)
		assert.Nil(t, msg.Headers[prabbit.HeaderUserID])
	case <-time.After(30 * time.Second):
		t.Fatal("no confirmation on privacy.events")
	}

	// A late held order of the erased customer opens its ticket as the erase leaves one.
	held, _ := json.Marshal(map[string]any{"orderId": "po-late", "sagaId": "s-1", "customerId": customer, "reasons": []string{"arrears"}})
	publishRouted(t, conn, orderExchange, "evt.order.management.held", held)
	require.Eventually(t, func() bool {
		var n int64
		require.NoError(t, db.Table("trouble_tickets").Where("order_id = ? AND customer_id LIKE 'erased-%' AND name = '' AND description = ''", "po-late").Count(&n).Error)
		return n == 1
	}, 30*time.Second, 100*time.Millisecond, "the late ticket was not stored anonymised")

	// A malformed body is dead-lettered without an erase.
	require.NoError(t, pub.Publish(context.Background(), erasureExchange, evtCustomerDeleted, map[string]any{"id": 42}))
	time.Sleep(time.Second)
	name, cust = ticketOf(others)
	assert.Equal(t, "Call Jane Doe", name)
	assert.Equal(t, other, cust)
}
