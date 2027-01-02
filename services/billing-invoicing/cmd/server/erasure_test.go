package main

import (
	"context"
	"errors"
	"strings"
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
	"tmf/pkg/rabbitmq"
)

const testErasureQueue = "q.billing-invoicing.customer.erasure"

// envWithErasure is the environment of a service with the erasure consumer on: the development
// environment lets the erasure keys fall back to the public development keys.
func envWithErasure(dbURL, queue string) map[string]string {
	return map[string]string{"DB_URL": dbURL, erasureQueueEnv: queue, erasure.EnvAppEnv: "test"}
}

// With the consumer on, the erasure keys are required: without ERASURE_REF_KEY (and outside the
// development environments) the service does not start.
func TestRun_ErasureConsumerRefusesToStartWithoutTheKeys(t *testing.T) {
	err := run(context.Background(), envWith(map[string]string{"DB_URL": newDatabase(t, "inv_erkeys"), erasureQueueEnv: testErasureQueue}))

	require.ErrorIs(t, err, erasure.ErrKeysMissing)
}

func TestRun_ErasureConsumerFailures(t *testing.T) {
	orig := newConsumerFunc
	defer func() { newConsumerFunc = orig }()

	t.Run("create the consumer", func(t *testing.T) {
		newConsumerFunc = func(_ *amqp.Connection, _, queue string, _ ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error) {
			if queue == testErasureQueue {
				return nil, errors.New("channel refused")
			}
			return fakeConsumer{}, nil
		}

		err := run(context.Background(), envWith(envWithErasure(newDatabase(t, "inv_ercreate"), testErasureQueue)))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer "+testErasureQueue)
	})

	t.Run("subscribe", func(t *testing.T) {
		newConsumerFunc = func(*amqp.Connection, string, string, ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error) {
			return fakeConsumer{failOn: evtCustomerDeleted}, nil
		}

		err := run(context.Background(), envWith(envWithErasure(newDatabase(t, "inv_ersub"), testErasureQueue)))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to subscribe "+testErasureQueue+" to evt.customer.deleted")
	})
}

// TestRun_ErasesACustomerOnEvtCustomerDeleted drives the real wiring: evt.customer.deleted published
// to customer.events is consumed from the service's own queue, the outbox rows naming the customer
// are scrubbed (never relayed) and the confirmation is relayed to privacy.events without the
// customer's id. A body that is not an id is dead-lettered and changes nothing.
func TestRun_ErasesACustomerOnEvtCustomerDeleted(t *testing.T) {
	dbURL := newDatabase(t, "inv_erase")
	customer, other := uuid.NewString(), uuid.NewString()
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, _ := db.DB()
	t.Cleanup(func() { _ = sqlDB.Close() })

	startServiceWith(t, dbURL, envWithErasure(dbURL, testErasureQueue))

	// FAILED and not due for a day: the relay leaves the rows to the erase.
	seed := func(cust string) string {
		id := uuid.NewString()
		require.NoError(t, db.Exec(`INSERT INTO outbox_events (id, routing_key, payload, headers, status, next_attempt_at)
			VALUES (?, 'evt.bill.issued', ?::jsonb, '{}'::jsonb, 'FAILED', now() + interval '1 day')`,
			id, `{"billId":"b","customerId":"`+cust+`","billingAccountId":"`+cust+`"}`).Error)
		return id
	}
	mine, theirs := seed(customer), seed(other)
	payload := func(id string) string {
		var p string
		require.NoError(t, db.Raw(`SELECT payload::text FROM outbox_events WHERE id = ?`, id).Scan(&p).Error)
		return p
	}

	publish := func(body any) {
		pub, err := rabbitmq.NewPublisher(brokerURL)
		require.NoError(t, err)
		defer func() { _ = pub.Close() }()
		require.NoError(t, pub.Publish(context.Background(), erasureExchange, evtCustomerDeleted, body))
	}
	// The queue is provisioned by the consumer asynchronously: an event published before it is bound
	// is dropped, so it is republished until the erase shows (the erase is idempotent).
	require.Eventually(t, func() bool {
		publish(map[string]string{"id": customer})
		time.Sleep(300 * time.Millisecond)
		return strings.Contains(payload(mine), "redacted")
	}, 30*time.Second, 100*time.Millisecond, "the customer was not erased")

	assert.Contains(t, payload(theirs), other, "another customer is untouched")
	var status string
	require.NoError(t, db.Raw(`SELECT status FROM outbox_events WHERE id = ?`, mine).Scan(&status).Error)
	assert.Equal(t, "DEAD", status, "a scrubbed row is never relayed")

	var conf sent
	require.Eventually(t, func() bool {
		for _, e := range testPublisher.snapshot() {
			if e.Key == erasure.ConfirmationRoutingKey {
				conf = e
				return true
			}
		}
		return false
	}, 30*time.Second, 50*time.Millisecond, "no confirmation relayed")
	assert.Equal(t, erasure.ConfirmationExchange, conf.Exchange)
	assert.NotContains(t, conf.Body, customer, "the confirmation carries a ref, never the id")
	assert.Contains(t, conf.Body, `"service":"billing-invoicing"`)

	// A malformed body is dead-lettered without an erase.
	publish(map[string]any{"id": 42})
	time.Sleep(time.Second)
	assert.Contains(t, payload(theirs), other)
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
	newConsumerFunc = func(_ *amqp.Connection, _, queue string, _ ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error) {
		mu.Lock()
		defer mu.Unlock()
		rec = append(rec, queue)
		return fakeConsumer{}, nil
	}
	defer func() { newConsumerFunc = orig }()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, envWith(envWithErasure(newDatabase(t, "inv_eroff"), ""))) }()
	require.Eventually(t, func() bool { return len(queues()) == 1 }, 30*time.Second, 50*time.Millisecond)
	cancel()
	require.NoError(t, <-done)

	assert.Equal(t, []string{terminationQueue}, queues())
}
