package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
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

// The service refuses to start without the key of the erasure ledger unless APP_ENV is a
// development one.
func TestRun_RefusesToStartWithoutTheErasureKey(t *testing.T) {
	for _, appEnv := range []string{"", "staging"} {
		err := run(context.Background(), func(k string) string {
			if k == "APP_ENV" {
				return appEnv
			}
			return testEnv(k)
		})
		require.ErrorIs(t, err, erasure.ErrKeysMissing, "APP_ENV=%q", appEnv)
	}
}

func TestRun_StartsWithTheErasureKeyOutsideDevelopment(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(500 * time.Millisecond); cancel() }()
	require.NoError(t, run(ctx, func(k string) string {
		switch k {
		case "APP_ENV":
			return "staging"
		case "ERASURE_REF_KEY":
			return strings.Repeat("ab", 32)
		}
		return testEnv(k)
	}))
}

func TestRun_PublisherFails(t *testing.T) {
	orig := newPublisher
	newPublisher = func(string) (prabbit.Publisher, error) { return nil, errors.New("broker refused") }
	defer func() { newPublisher = orig }()

	err := run(context.Background(), testEnv)

	require.ErrorContains(t, err, "failed to create publisher: broker refused")
}

// The erasure consumer is built after the order consumer: its failures fail the start-up and close
// the other.
func TestRun_ErasureConsumerFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		createErr error
		subErr    error
		want      string
	}{
		"create":    {createErr: errors.New("channel refused"), want: "failed to create consumer q.agreement.customer.erasure"},
		"subscribe": {subErr: errors.New("bind refused"), want: "failed to subscribe q.agreement.customer.erasure: failed to bind evt.customer.deleted"},
	} {
		t.Run(name, func(t *testing.T) {
			orig := newConsumerFunc
			newConsumerFunc = func(_ *amqp.Connection, _, queue string, _ ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
				if queue == erasureQueue {
					return erasureFake{err: tc.subErr}, tc.createErr
				}
				return erasureFake{}, nil
			}
			defer func() { newConsumerFunc = orig }()

			err := run(context.Background(), testEnv)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// Shutting down closes both consumers the supervisor builder returned, the erasure one included.
func TestRun_ShutdownClosesTheErasureConsumer(t *testing.T) {
	closed := map[string]*atomic.Int32{agreementQueue: {}, erasureQueue: {}}
	built := make(chan struct{}, 2)
	orig := newConsumerFunc
	newConsumerFunc = func(_ *amqp.Connection, _, queue string, _ ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
		built <- struct{}{}
		return closeCounter{closed: closed[queue]}, nil
	}
	defer func() { newConsumerFunc = orig }()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, testEnv) }()
	for range 2 {
		select {
		case <-built:
		case <-time.After(60 * time.Second):
			t.Fatal("consumers were not built")
		}
	}
	cancel()
	require.NoError(t, <-done)

	assert.EqualValues(t, 1, closed[erasureQueue].Load(), "the erasure consumer is closed")
	assert.EqualValues(t, 1, closed[agreementQueue].Load(), "the order consumer is closed")
}

type closeCounter struct{ closed *atomic.Int32 }

func (closeCounter) Subscribe(string, prabbit.ConsumerHandler) error { return nil }
func (c closeCounter) Close() error                                  { c.closed.Add(1); return nil }

type erasureFake struct{ err error }

func (f erasureFake) Subscribe(string, prabbit.ConsumerHandler) error { return f.err }
func (erasureFake) Close() error                                      { return nil }

// The whole path through a real broker and database: an order completes (an agreement exists), the
// customer is deleted (evt.customer.deleted on customer.events), the agreement is anonymised and the
// confirmation arrives without the id; a redelivery confirms again with nothing found; a late
// order-completed event of the erased customer creates only an anonymised agreement; a malformed body
// is dead-lettered.
func TestRun_ErasesACustomerEndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "agreement_erase_e2e")
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, func(k string) string {
			switch k {
			case "DB_URL":
				return dbURL
			case "HTTP_PORT":
				return testProbePort
			}
			return testEnv(k)
		})
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	port := probePort()
	waitProbe(t, port, "/readyz", http.StatusOK)
	db := openTestDB(t, dbURL)
	count := func(query string, args ...any) int {
		var n int
		require.NoError(t, db.Raw(query, args...).Scan(&n).Error)
		return n
	}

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
	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	customer := strings.ToUpper(uuid.NewString())
	orderID := uuid.NewString()
	completed := func(order, cust string) {
		_ = pub.Publish(context.Background(), "ex.domain.order", prabbit.EvtOrderManagementCompleted, map[string]any{
			"sagaId": "saga-of-jane-doe", "orderId": order, "customerId": cust, "status": "COMPLETED",
			"items": []map[string]any{{"id": "i1", "offeringId": "off-1"}},
		})
	}
	// The queues are bound asynchronously: publish until the agreement exists (the creation is idempotent).
	require.Eventually(t, func() bool {
		completed(orderID, customer)
		return count(`SELECT count(*) FROM agreements WHERE order_id = ?`, orderID) == 1
	}, 30*time.Second, 200*time.Millisecond, "the agreement was not created")
	canonical := strings.ToLower(customer)
	require.Equal(t, 1, count(`SELECT count(*) FROM agreements WHERE customer_id = ?`, canonical), "stored in the canonical form")

	// The erase queue is bound asynchronously too: publish until its confirmation arrives.
	erase := func(id string, want erasure.Outcome) erasure.Confirmation {
		var got erasure.Confirmation
		require.Eventually(t, func() bool {
			_ = pub.Publish(context.Background(), customerEventsExchange, "evt.customer.deleted", map[string]string{"id": id})
			select {
			case m := <-confirmations:
				var c erasure.Confirmation
				require.NoError(t, json.Unmarshal(m.Body, &c))
				got = c
				return c.Outcome == want
			case <-time.After(time.Second):
				return false
			}
		}, 30*time.Second, 100*time.Millisecond, "no %s confirmation for %s", want, id)
		return got
	}
	keys, err := erasure.LoadConsumerKeys(func(k string) string { return map[string]string{"APP_ENV": "test"}[k] })
	require.NoError(t, err)

	// The id arrives in upper case: it is the same customer.
	c := erase(customer, erasure.OutcomeErased)
	assert.Equal(t, "agreement", c.Service)
	assert.Equal(t, keys.CustomerRef(canonical), c.CustomerRef)
	assert.EqualValues(t, 1, c.Counts["agreements"])
	body, _ := json.Marshal(c)
	assert.NotContains(t, strings.ToLower(string(body)), canonical, "the confirmation never carries the id")
	assert.Zero(t, count(`SELECT count(*) FROM agreements WHERE customer_id = ?`, canonical))
	assert.Equal(t, 1, count(`SELECT count(*) FROM agreements WHERE order_id = ? AND customer_id LIKE 'erased-%' AND saga_id = ''`, orderID), "the contract is kept")
	assert.Zero(t, count(`SELECT count(*) FROM audit.logged_actions WHERE original_data::text ILIKE ? OR new_data::text ILIKE ? OR user_name ILIKE ? OR new_data::text LIKE '%saga-of-jane-doe%'`,
		"%"+canonical+"%", "%"+canonical+"%", "%"+canonical+"%"))

	// A redelivery changes nothing and confirms again.
	erase(canonical, erasure.OutcomeNothingFound)

	// A late order-completed event of the erased customer stores only an anonymised agreement.
	lateOrder := uuid.NewString()
	require.Eventually(t, func() bool {
		completed(lateOrder, customer)
		return count(`SELECT count(*) FROM agreements WHERE order_id = ?`, lateOrder) == 1
	}, 30*time.Second, 200*time.Millisecond, "the late order's agreement was not stored")
	assert.Equal(t, 1, count(`SELECT count(*) FROM agreements WHERE order_id = ? AND customer_id LIKE 'erased-%' AND saga_id = ''`, lateOrder))
	assert.Zero(t, count(`SELECT count(*) FROM agreements WHERE customer_id = ?`, canonical))

	// A malformed body is dead-lettered at once, not retried.
	require.NoError(t, pub.Publish(context.Background(), customerEventsExchange, "evt.customer.deleted", map[string]any{"id": 7}))
	require.Eventually(t, func() bool {
		dch, err := conn.Channel()
		require.NoError(t, err)
		defer func() { _ = dch.Close() }()
		dlq, err := dch.QueueDeclarePassive("q.agreement.customer.erasure.dlq", true, false, false, false, nil)
		return err == nil && dlq.Messages == 1
	}, 30*time.Second, 200*time.Millisecond, "the malformed body was not dead-lettered")
}

// openTestDB opens a handle on the database at url, closed with the test.
func openTestDB(t *testing.T, url string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(gormPostgres.Open(url), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}
