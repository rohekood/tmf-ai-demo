package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	rabbitmqContainer "github.com/testcontainers/testcontainers-go/modules/rabbitmq"

	"tmf/pkg/rabbitmq"
)

// fakeConsumer is a consumer whose Subscribe can be made to fail.
type fakeConsumer struct{ subscribeErr error }

func (f fakeConsumer) Subscribe(string, rabbitmq.ConsumerHandler) error { return f.subscribeErr }
func (fakeConsumer) Close() error                                       { return nil }

func TestRun_ConsumerFailures(t *testing.T) {
	env := func(t *testing.T) map[string]string {
		return map[string]string{"DB_URL": newDatabase(t), "RABBITMQ_URL": brokerURL}
	}
	useFakePublisher(t)

	t.Run("dial", func(t *testing.T) {
		orig := dialRabbit
		dialRabbit = func(string) (*amqp.Connection, error) { return nil, errors.New("broker down") }
		defer func() { dialRabbit = orig }()
		err := run(context.Background(), envOf(env(t)))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to connect to RabbitMQ")
	})
	t.Run("create consumer", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error) {
			return nil, errors.New("channel refused")
		}
		defer func() { newConsumerFunc = orig }()
		err := run(context.Background(), envOf(env(t)))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.appointment.order.cancel")
	})
	t.Run("subscribe", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error) {
			return fakeConsumer{subscribeErr: errors.New("bind refused")}, nil
		}
		defer func() { newConsumerFunc = orig }()
		err := run(context.Background(), envOf(env(t)))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to subscribe q.appointment.order.cancel to evt.order.management.cancelled")
	})
}

// A cancelled product order releases its appointment through a real broker: the order's live
// appointment (and its work order) is cancelled however often the event is delivered, another
// order's appointment is untouched, not_found changes nothing, a rebooking after the cancel is
// possible, and an event that cannot be processed is dead-lettered.
func TestRun_CancelsTheAppointmentOfACancelledProductOrder(t *testing.T) {
	addr, stop, done, _ := startRun(t)
	defer func() {
		stop()
		require.NoError(t, <-done)
	}()
	base := "http://" + addr
	tue := nextTuesday10()
	book := func(order string, hour time.Duration) string {
		t.Helper()
		code, body := call(t, http.MethodPost, base+appts, slotBody(tue.Add(hour), `,"relatedEntity":[{"id":"`+order+`","role":"productOrder"}]`))
		require.Equal(t, http.StatusCreated, code, body)
		var a struct{ ID string }
		require.NoError(t, json.Unmarshal([]byte(body), &a))
		return a.ID
	}
	status := func(id string) string {
		t.Helper()
		_, body := call(t, http.MethodGet, base+appts+"/"+id, "")
		var a struct{ Status string }
		require.NoError(t, json.Unmarshal([]byte(body), &a))
		return a.Status
	}
	mine, other := book("po-1", 0), book("po-2", 2*time.Hour)

	code, body := call(t, http.MethodPost, base+appts, slotBody(tue.Add(4*time.Hour), `,"relatedEntity":[{"id":"po-1","role":"productOrder"}]`))
	assert.Equal(t, http.StatusConflict, code, "an order holds one live appointment: "+body)
	assert.Contains(t, body, `"code":"orderAlreadyBooked"`)

	conn, err := amqp.Dial(brokerURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	cancelled := func(order, result string) []byte {
		b, err := json.Marshal(map[string]string{"sagaId": "s", "orderId": order, "customerId": "c", "result": result})
		require.NoError(t, err)
		return b
	}
	publishRouted(t, conn, "evt.order.management.cancelled", cancelled("po-2", "not_found"))
	for range 2 {
		publishRouted(t, conn, "evt.order.management.cancelled", cancelled("po-1", "cancelled"))
	}
	require.Eventually(t, func() bool { return status(mine) == "cancelled" }, 30*time.Second, 50*time.Millisecond, "the appointment was not released")
	assert.Equal(t, "confirmed", status(other), "the other order keeps its appointment")

	// The malformed event comes last: once it is dead-lettered the events before it were handled.
	publishRouted(t, conn, "evt.order.management.cancelled", []byte("not json"))
	require.Eventually(t, func() bool {
		// A failed passive declare closes the channel, so use a fresh one each time.
		c2, err := conn.Channel()
		if err != nil {
			return false
		}
		defer func() { _ = c2.Close() }()
		q, err := c2.QueueDeclarePassive("q.appointment.order.cancel.dlq", true, false, false, false, nil)
		return err == nil && q.Messages >= 1
	}, 60*time.Second, 200*time.Millisecond)
	assert.Equal(t, "confirmed", status(other))

	// The order may book again once its appointment is cancelled.
	assert.NotEmpty(t, book("po-1", 4*time.Hour))
}

// publishRouted publishes body on ex.domain.order once a queue takes it: the service declares and
// binds its queue after it starts, so a publish before that is returned unrouted and is retried.
func publishRouted(t *testing.T, conn *amqp.Connection, key string, body []byte) {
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
		if err := ch.PublishWithContext(context.Background(), orderExchange, key, true, false,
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

// The production failure: the broker drops the service's connections while it runs, and the
// consumer is rebuilt on a new connection. Runs against a broker of its own: close_all_connections
// drops every client connection on it.
func TestRun_ResumesConsumingAfterBrokerConnectionLoss(t *testing.T) {
	ctx := context.Background()
	rmq, err := rabbitmqContainer.Run(ctx, "rabbitmq:3.12-management-alpine")
	t.Cleanup(func() {
		if rmq != nil {
			_ = rmq.Terminate(ctx)
		}
	})
	require.NoError(t, err)
	url, err := rmq.AmqpURL(ctx)
	require.NoError(t, err)
	require.NoError(t, awaitBroker(url, brokerReadyTimeout), "rabbitmq container started but the broker is not ready")

	oldDelay, oldURL := rabbitRetryDelay, brokerURL
	rabbitRetryDelay, brokerURL = 750*time.Millisecond, url
	t.Cleanup(func() { rabbitRetryDelay, brokerURL = oldDelay, oldURL })

	_, stop, done, _ := startRun(t)
	consumers := func() int {
		conn, err := amqp.Dial(url)
		if err != nil {
			return -1
		}
		defer func() { _ = conn.Close() }()
		ch, err := conn.Channel()
		if err != nil {
			return -1
		}
		defer func() { _ = ch.Close() }()
		q, err := ch.QueueDeclarePassive("q.appointment.order.cancel", true, false, false, false, nil)
		if err != nil {
			return -1
		}
		return q.Consumers
	}
	require.Eventually(t, func() bool { return consumers() == 1 }, 60*time.Second, 200*time.Millisecond, "the queue must have a consumer")

	code, _, err := rmq.Exec(ctx, []string{"rabbitmqctl", "close_all_connections", "test"})
	require.NoError(t, err)
	require.Equal(t, 0, code)
	// Gone first, then back on a new connection.
	require.Eventually(t, func() bool { return consumers() == 0 }, 30*time.Second, 50*time.Millisecond)
	require.Eventually(t, func() bool { return consumers() == 1 }, 60*time.Second, 200*time.Millisecond, "the consumer was not rebuilt")

	stop()
	require.NoError(t, <-done)
}
