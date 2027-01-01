package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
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

// erasureEnv turns the erasure consumer on (the development key: APP_ENV=test).
func erasureEnv(overrides map[string]string) func(string) string {
	all := map[string]string{erasureQueueEnv: erasureTestQueue, "APP_ENV": "test"}
	for k, v := range overrides {
		all[k] = v
	}
	return envWith(all)
}

const erasureTestQueue = "q.customer-engagement.customer.erasure"

// The consumer is off while the queue variable is unset: the service starts without the erasure key
// (even outside development: APP_ENV staging), consumes only its two queues and builds no publisher.
func TestRun_ErasureConsumerIsOffByDefault(t *testing.T) {
	var mu sync.Mutex
	var built []string
	orig := newConsumerFunc
	newConsumerFunc = func(_ *amqp.Connection, _, queue string, _ ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
		mu.Lock()
		defer mu.Unlock()
		built = append(built, queue)
		return erasureFake{}, nil
	}
	defer func() { newConsumerFunc = orig }()
	var publishers atomic.Int32
	origPub := newPublisher
	newPublisher = func(string) (prabbit.Publisher, error) { publishers.Add(1); return nil, errors.New("not wanted") }
	defer func() { newPublisher = origPub }()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "engagement_erasure_off"), "APP_ENV": "staging"}))
	}()
	require.Eventually(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(built) == 2 }, 60*time.Second, 20*time.Millisecond)
	cancel()
	require.NoError(t, <-done)

	assert.Equal(t, []string{engagementQueue, billQueue}, built)
	assert.Zero(t, publishers.Load(), "no publisher is built while the consumer is off")
}

// With the consumer on, the service refuses to start without the key of the erasure ledger unless
// APP_ENV is a development one.
func TestRun_RefusesToStartWithoutTheErasureKey(t *testing.T) {
	for _, appEnv := range []string{"", "staging"} {
		err := run(context.Background(), erasureEnv(map[string]string{"APP_ENV": appEnv}))
		require.ErrorIs(t, err, erasure.ErrKeysMissing, "APP_ENV=%q", appEnv)
	}
}

func TestRun_StartsWithTheErasureKeyOutsideDevelopment(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(time.Second); cancel() }()
	require.NoError(t, run(ctx, erasureEnv(map[string]string{
		"APP_ENV": "staging", "ERASURE_REF_KEY": strings.Repeat("ab", 32), "DB_URL": newDatabase(t, "engagement_erasure_key"),
	})))
}

func TestRun_PublisherFails(t *testing.T) {
	orig := newPublisher
	newPublisher = func(string) (prabbit.Publisher, error) { return nil, errors.New("broker refused") }
	defer func() { newPublisher = orig }()

	err := run(context.Background(), erasureEnv(map[string]string{"DB_URL": newDatabase(t, "engagement_erasure_pub")}))

	require.ErrorContains(t, err, "failed to create publisher: broker refused")
}

// The erasure consumer is built last: its failures fail the start-up and close the other two.
func TestRun_ErasureConsumerFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		createErr error
		subErr    error
		want      string
	}{
		"create":    {createErr: errors.New("channel refused"), want: "failed to create consumer " + erasureTestQueue},
		"subscribe": {subErr: errors.New("bind refused"), want: "failed to subscribe " + erasureTestQueue + ": failed to bind evt.customer.deleted"},
	} {
		t.Run(name, func(t *testing.T) {
			var closed atomic.Int32
			orig := newConsumerFunc
			newConsumerFunc = func(_ *amqp.Connection, _, queue string, _ ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
				if queue == erasureTestQueue {
					return erasureFake{err: tc.subErr}, tc.createErr
				}
				return atomicCloser{closed: &closed}, nil
			}
			defer func() { newConsumerFunc = orig }()

			err := run(context.Background(), erasureEnv(map[string]string{"DB_URL": newDatabase(t, "engagement_erasure_fail")}))

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.EqualValues(t, 2, closed.Load(), "the order and bill consumers are closed")
		})
	}
}

// Shutting down closes the three consumers the supervisor builder returned, the erasure one included.
func TestRun_ShutdownClosesTheErasureConsumer(t *testing.T) {
	closed := map[string]*atomic.Int32{engagementQueue: {}, billQueue: {}, erasureTestQueue: {}}
	built := make(chan struct{}, 3)
	orig := newConsumerFunc
	newConsumerFunc = func(_ *amqp.Connection, _, queue string, _ ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
		built <- struct{}{}
		return atomicCloser{closed: closed[queue]}, nil
	}
	defer func() { newConsumerFunc = orig }()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, erasureEnv(map[string]string{"DB_URL": newDatabase(t, "engagement_erasure_close")}))
	}()
	for range 3 {
		select {
		case <-built:
		case <-time.After(60 * time.Second):
			t.Fatal("consumers were not built")
		}
	}
	cancel()
	require.NoError(t, <-done)

	for queue, n := range closed {
		assert.EqualValues(t, 1, n.Load(), "%s is closed", queue)
	}
}

type erasureFake struct{ err error }

func (f erasureFake) Subscribe(string, prabbit.ConsumerHandler) error { return f.err }
func (erasureFake) Close() error                                      { return nil }

// atomicCloser counts Close calls made from the supervisor's goroutine.
type atomicCloser struct{ closed *atomic.Int32 }

func (atomicCloser) Subscribe(string, prabbit.ConsumerHandler) error { return nil }
func (c atomicCloser) Close() error                                  { c.closed.Add(1); return nil }

// The whole path through a real broker and database: an order completes (a notification and points
// exist), the customer is deleted (evt.customer.deleted on customer.events), their messages and points
// are gone and the confirmation arrives without the id; a redelivery confirms again with nothing found;
// a late completed event of the erased customer stores nothing; a malformed body is dead-lettered.
func TestRun_ErasesACustomerEndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "engagement_erase_e2e")
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, erasureEnv(map[string]string{"DB_URL": dbURL, "HTTP_PORT": testProbePort})) }()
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

	// "cust-" makes the Customer Management stand-in answer Individual (B2C).
	canonical := "cust-" + uuid.NewString()
	orderID := uuid.NewString()
	completed := func(order, cust string) {
		_ = pub.Publish(context.Background(), "ex.domain.order", prabbit.EvtOrderManagementCompleted, map[string]any{
			"sagaId": uuid.NewString(), "orderId": order, "customerId": cust,
			"items": []map[string]any{{"id": "i1", "quantity": 1, "currency": "EUR",
				"itemPrice": []map[string]any{{"priceType": "recurring", "unitPrice": 100, "taxRate": 0.25, "currency": "EUR"}}}},
		})
	}
	// The queues are bound asynchronously: publish until the data exists (every step is idempotent).
	require.Eventually(t, func() bool {
		completed(orderID, canonical)
		return count(`SELECT count(*) FROM communication_messages WHERE customer_id = ?`, canonical) == 1 &&
			count(`SELECT count(*) FROM loyalty_accounts WHERE customer_id = ?`, canonical) == 1
	}, 30*time.Second, 200*time.Millisecond, "the notification and the account were not created")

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

	c := erase(canonical, erasure.OutcomeErased)
	assert.Equal(t, "customer-engagement", c.Service)
	assert.Equal(t, keys.CustomerRef(canonical), c.CustomerRef)
	assert.EqualValues(t, 1, c.Counts["communication_messages"])
	assert.EqualValues(t, 1, c.Counts["loyalty_accounts"])
	assert.EqualValues(t, 1, c.Counts["loyalty_accruals"])
	assert.EqualValues(t, 1, c.Counts["loyalty_transactions"])
	body, _ := json.Marshal(c)
	assert.NotContains(t, strings.ToLower(string(body)), canonical, "the confirmation never carries the id")
	for _, table := range []string{"communication_messages", "loyalty_accounts", "loyalty_accruals", "loyalty_transactions"} {
		assert.Zero(t, count(`SELECT count(*) FROM `+table+` WHERE customer_id = ?`, canonical), table)
	}
	assert.Zero(t, count(`SELECT count(*) FROM audit.logged_actions WHERE original_data::text ILIKE ? OR new_data::text ILIKE ? OR user_name ILIKE ?`,
		"%"+canonical+"%", "%"+canonical+"%", "%"+canonical+"%"))

	// A redelivery changes nothing and confirms again.
	erase(canonical, erasure.OutcomeNothingFound)

	// A late completed event of the erased customer stores nothing (and is not dead-lettered: the
	// customer is never looked up). Another customer's event, behind it, is processed.
	other := "cust-" + uuid.NewString()
	require.Eventually(t, func() bool {
		completed(uuid.NewString(), canonical)
		completed(uuid.NewString(), other)
		return count(`SELECT count(*) FROM loyalty_accounts WHERE customer_id = ?`, other) == 1
	}, 30*time.Second, 200*time.Millisecond, "the other customer's order was not processed")
	for _, table := range []string{"communication_messages", "loyalty_accounts", "loyalty_accruals", "loyalty_transactions", "dead_lettered_completions"} {
		assert.Zero(t, count(`SELECT count(*) FROM `+table+` WHERE customer_id = ?`, canonical), "%s: nothing of the erased customer is stored again", table)
	}

	// A malformed body is dead-lettered at once, not retried.
	require.NoError(t, pub.Publish(context.Background(), customerEventsExchange, "evt.customer.deleted", map[string]any{"id": 7}))
	require.Eventually(t, func() bool {
		dch, err := conn.Channel()
		require.NoError(t, err)
		defer func() { _ = dch.Close() }()
		dlq, err := dch.QueueDeclarePassive(erasureTestQueue+".dlq", true, false, false, false, nil)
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
