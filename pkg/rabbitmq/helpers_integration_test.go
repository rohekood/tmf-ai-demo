package rabbitmq_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/require"
)

const waitFor = 5 * time.Second

func uniq(prefix string) string { return prefix + "." + uuid.NewString() }

// rawChannel opens an independent connection + channel against the test broker.
func rawChannel(t *testing.T) (*amqp.Connection, *amqp.Channel) {
	t.Helper()
	conn, err := amqp.Dial(amqpURL)
	require.NoError(t, err)
	ch, err := conn.Channel()
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn, ch
}

// declareBoundQueue declares a durable topic exchange and a durable queue bound with key.
func declareBoundQueue(t *testing.T, ch *amqp.Channel, ex, q, key string) {
	t.Helper()
	require.NoError(t, ch.ExchangeDeclare(ex, "topic", true, false, false, false, nil))
	_, err := ch.QueueDeclare(q, true, false, false, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(q, key, ex, false, nil))
}

// readyMessages returns the number of ready (unconsumed) messages in the queue.
func readyMessages(t *testing.T, ch *amqp.Channel, q string) int {
	t.Helper()
	info, err := ch.QueueDeclarePassive(q, true, false, false, false, nil)
	require.NoError(t, err)
	return info.Messages
}

func publishRaw(t *testing.T, ch *amqp.Channel, ex, key string, p amqp.Publishing) {
	t.Helper()
	require.NoError(t, ch.PublishWithContext(context.Background(), ex, key, false, false, p))
}

// unconnectedURL points at a port nothing listens on.
const unconnectedURL = "amqp://guest:guest@127.0.0.1:1/"

// closedConn returns a connection that is already closed, so opening a channel fails.
func closedConn(t *testing.T) *amqp.Connection {
	t.Helper()
	conn, err := amqp.Dial(amqpURL)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	return conn
}

// limitedDialer dials the test broker with the client-side channel limit capped at max.
func limitedDialer(max uint16) func(string) (*amqp.Connection, error) {
	return func(url string) (*amqp.Connection, error) {
		return amqp.DialConfig(url, amqp.Config{
			ChannelMax: max,
			Heartbeat:  10 * time.Second,
			Locale:     "en_US",
		})
	}
}

// declareBoundQueueWithDLX is declareBoundQueue with the dead-letter arguments a
// pkg/rabbitmq consumer declares, so the consumer's own declare matches (idempotent).
func declareBoundQueueWithDLX(t *testing.T, ch *amqp.Channel, ex, q, key string) {
	t.Helper()
	require.NoError(t, ch.ExchangeDeclare(ex, "topic", true, false, false, false, nil))
	_, err := ch.QueueDeclare(q, true, false, false, false, amqp.Table{"x-dead-letter-exchange": q + ".dlx"})
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(q, key, ex, false, nil))
}
