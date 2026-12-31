package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
)

// The service refuses to start without the key of the erasure ledger unless APP_ENV is a
// development one, and starts with it anywhere.
func TestRun_RefusesToStartWithoutTheErasureKey(t *testing.T) {
	for _, appEnv := range []string{"", "staging"} {
		err := run(context.Background(), envOf(map[string]string{
			"DB_URL": "postgres://nobody:x@127.0.0.1:1/none?sslmode=disable", "RABBITMQ_URL": brokerURL,
			"APP_ENV": appEnv, "ERASURE_REF_KEY": " ",
		}))
		require.ErrorIs(t, err, erasure.ErrKeysMissing, "APP_ENV=%q", appEnv)
	}
}

func TestRun_StartsWithTheErasureKeyOutsideDevelopment(t *testing.T) {
	addr, stop, done, _ := startRunWith(t, map[string]string{
		"APP_ENV": "staging", "APPOINTMENT_WFM_ALLOW_STANDIN": "true", "ERASURE_REF_KEY": strings.Repeat("ab", 32)})
	code, body := call(t, http.MethodGet, "http://"+addr+"/readyz", "")
	assert.Equal(t, http.StatusOK, code, body)
	stop()
	require.NoError(t, <-done)
}

// The erasure consumer is built after the order consumer: its failures fail the start-up and close
// the consumer built before it.
func TestRun_ErasureConsumerFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		createErr error
		subErr    error
		want      string
	}{
		"create":    {createErr: errors.New("channel refused"), want: "failed to create consumer q.appointment.customer.erasure"},
		"subscribe": {subErr: errors.New("bind refused"), want: "failed to subscribe q.appointment.customer.erasure to evt.customer.deleted"},
	} {
		t.Run(name, func(t *testing.T) {
			orig := newConsumerFunc
			closed := 0
			newConsumerFunc = func(_ *amqp.Connection, _, queue string, _ ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error) {
				if queue == defaultErasureQueue {
					return &countingConsumer{err: tc.subErr, closed: &closed}, tc.createErr
				}
				return &countingConsumer{closed: &closed}, nil
			}
			defer func() { newConsumerFunc = orig }()
			useFakePublisher(t)

			err := run(context.Background(), envOf(map[string]string{"DB_URL": newDatabase(t), "RABBITMQ_URL": brokerURL}))

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.GreaterOrEqual(t, closed, 1, "the consumers built before the failure are closed")
		})
	}
}

type countingConsumer struct {
	err    error
	closed *int
}

func (c *countingConsumer) Subscribe(string, rabbitmq.ConsumerHandler) error { return c.err }
func (c *countingConsumer) Close() error                                     { *c.closed++; return nil }

// APPOINTMENT_ERASURE_QUEUE names the queue the erasure is consumed from, bound to customer.events.
func TestRun_ErasureQueueIsConfigurable(t *testing.T) {
	var queues, exchanges []string
	orig := newConsumerFunc
	newConsumerFunc = func(_ *amqp.Connection, exchange, queue string, _ ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error) {
		queues, exchanges = append(queues, queue), append(exchanges, exchange)
		return &countingConsumer{closed: new(int)}, nil
	}
	defer func() { newConsumerFunc = orig }()

	_, stop, done, _ := startRunWith(t, map[string]string{"APPOINTMENT_ERASURE_QUEUE": "q.custom.erasure"})
	stop()
	require.NoError(t, <-done)

	assert.Equal(t, []string{orderCancelQueue, "q.custom.erasure"}, queues)
	assert.Equal(t, []string{orderExchange, "customer.events"}, exchanges)
	assert.Equal(t, "q.appointment.customer.erasure", defaultErasureQueue)
}

// publishTo publishes body to the exchange once a queue takes it: the service declares and binds its
// queue after it starts, so a publish before that is returned unrouted and is retried.
func publishTo(t *testing.T, conn *amqp.Connection, exchange, key string, body []byte) {
	t.Helper()
	require.Eventually(t, func() bool {
		ch, err := conn.Channel()
		if err != nil {
			return false
		}
		defer func() { _ = ch.Close() }()
		if err := ch.Confirm(false); err != nil {
			return false
		}
		returns := ch.NotifyReturn(make(chan amqp.Return, 1))
		confirms := ch.NotifyPublish(make(chan amqp.Confirmation, 1))
		if err := ch.ExchangeDeclare(exchange, "topic", true, false, false, false, nil); err != nil {
			return false
		}
		if err := ch.PublishWithContext(context.Background(), exchange, key, true, false,
			amqp.Publishing{ContentType: "application/json", Body: body}); err != nil {
			return false
		}
		select {
		case c := <-confirms:
			select {
			case <-returns:
				return false
			default:
			}
			return c.Ack
		case <-time.After(5 * time.Second):
			return false
		}
	}, 30*time.Second, 100*time.Millisecond, "the event was not routed to a queue")
}

// The whole path through a real broker and database: a deleted customer's appointments lose the
// customer, the order and the place, the visit that had not happened is cancelled and withdrawn from the
// workforce system, the audit rows and the outbox rows are scrubbed, the confirmation reaches
// privacy.events through the relay, a redelivery confirms again, another customer's booking is
// untouched, a booking for the erased customer is refused, and a malformed body is dead-lettered.
func TestRun_ErasesACustomerEndToEnd(t *testing.T) {
	dbURL := newDatabase(t)
	addr, stop, done, fake := startRunWith(t, map[string]string{"APPOINTMENT_STANDIN_SEED_CREW": "true", "DB_URL": dbURL})
	defer func() {
		stop()
		require.NoError(t, <-done)
	}()
	base := "http://" + addr
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()
	count := func(query string, args ...any) int {
		var n int
		require.NoError(t, db.Raw(query, args...).Scan(&n).Error)
		return n
	}

	const upper, lower = "0A1B2C3D-0000-4000-8000-ABCDEF012345", "0a1b2c3d-0000-4000-8000-abcdef012345"
	tue := nextTuesday10()
	book := func(customer, order string, hour time.Duration) (int, string) {
		return call(t, http.MethodPost, base+appts, slotBody(tue.Add(hour),
			`,"relatedParty":[{"id":"`+customer+`","role":"customer"}],"relatedEntity":[{"id":"`+order+`","role":"productOrder"}]`))
	}
	code, body := book(upper, "po-erase", 0)
	require.Equal(t, http.StatusCreated, code, body)
	var mine struct{ ID string }
	require.NoError(t, json.Unmarshal([]byte(body), &mine))
	code, body = book("someone-else", "po-other", 2*time.Hour)
	require.Equal(t, http.StatusCreated, code, body)
	assert.Equal(t, 1, count(`SELECT count(*) FROM appointments WHERE customer_id = ?`, lower), "booked under the canonical id")

	conn, err := amqp.Dial(brokerURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	deleted := func(id string) []byte {
		b, err := json.Marshal(map[string]string{"id": id})
		require.NoError(t, err)
		return b
	}
	confirmations := func() []erasure.Confirmation {
		var out []erasure.Confirmation
		for _, e := range fake.snapshot() {
			if e.Key == erasure.ConfirmationRoutingKey {
				assert.Equal(t, erasure.ConfirmationExchange, e.Exchange, "the confirmation goes to privacy.events")
				assert.Nil(t, e.User, "the confirmation carries no user")
				var c erasure.Confirmation
				require.NoError(t, json.Unmarshal([]byte(e.Body), &c))
				out = append(out, c)
			}
		}
		return out
	}

	publishTo(t, conn, customerExchange, evtCustomerDeleted, deleted(upper))
	require.Eventually(t, func() bool { return len(confirmations()) >= 1 }, 30*time.Second, 100*time.Millisecond, "no confirmation")
	c := confirmations()[0]
	keys, err := erasure.LoadConsumerKeys(envOf(nil))
	require.NoError(t, err)
	assert.Equal(t, "appointment", c.Service)
	assert.Equal(t, erasure.OutcomeErased, c.Outcome)
	assert.Equal(t, keys.CustomerRef(lower), c.CustomerRef)
	assert.EqualValues(t, 1, c.Counts["appointments"])
	assert.EqualValues(t, 1, c.Counts["appointments_cancelled"])
	raw, _ := json.Marshal(c)
	assert.NotContains(t, string(raw), lower, "the confirmation never carries the id")

	assert.Zero(t, count(`SELECT count(*) FROM appointments WHERE customer_id = ? OR order_id = 'po-erase'`, lower))
	assert.Equal(t, 1, count(`SELECT count(*) FROM appointments WHERE customer_id = 'someone-else' AND order_id = 'po-other'`))
	assert.Equal(t, 1, count(`SELECT count(*) FROM appointments WHERE id = ? AND status = 'cancelled' AND place_id = ''`, mine.ID))
	assert.Zero(t, count(`SELECT count(*) FROM audit.logged_actions WHERE original_data::text LIKE '%po-erase%' OR new_data::text LIKE '%po-erase%' OR original_data::text LIKE ?`, "%"+lower+"%"))
	assert.Zero(t, count(`SELECT count(*) FROM outbox_events WHERE payload::text LIKE ?`, "%"+lower+"%"))
	assert.Zero(t, count(`SELECT count(*) FROM outbox_events WHERE status IN ('PENDING','FAILED') AND payload->>'redacted' = 'true'`), "a scrubbed row is never relayed")
	for _, e := range fake.snapshot() {
		assert.NotContains(t, e.Body, "po-erase", "nothing naming the order was relayed after the erase")
	}

	// The redelivery changes nothing and confirms again.
	publishTo(t, conn, customerExchange, evtCustomerDeleted, deleted(lower))
	require.Eventually(t, func() bool { return len(confirmations()) >= 2 }, 30*time.Second, 100*time.Millisecond, "no second confirmation")
	assert.Equal(t, erasure.OutcomeNothingFound, confirmations()[1].Outcome)

	// A booking for the erased customer is refused, and nothing is stored.
	code, body = book(lower, "po-late", 4*time.Hour)
	assert.Equal(t, http.StatusConflict, code, body)
	assert.Contains(t, body, `"code":"customerErased"`)
	assert.Zero(t, count(`SELECT count(*) FROM appointments WHERE order_id = 'po-late'`))

	// A malformed body is dead-lettered at once, not retried.
	publishTo(t, conn, customerExchange, evtCustomerDeleted, []byte(`{"id": 7}`))
	require.Eventually(t, func() bool {
		ch, err := conn.Channel()
		if err != nil {
			return false
		}
		defer func() { _ = ch.Close() }()
		q, err := ch.QueueDeclarePassive("q.appointment.customer.erasure.dlq", true, false, false, false, nil)
		return err == nil && q.Messages == 1
	}, 30*time.Second, 200*time.Millisecond, "the malformed body was not dead-lettered")
}
