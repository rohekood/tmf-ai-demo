package rabbitmq_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
)

func receive(t *testing.T, ch *amqp.Channel, q string) amqp.Delivery {
	t.Helper()
	msgs, err := ch.Consume(q, "", true, false, false, false, nil)
	require.NoError(t, err)
	select {
	case d := <-msgs:
		return d
	case <-time.After(waitFor):
		t.Fatal("timed out waiting for a message")
		return amqp.Delivery{}
	}
}

func TestPublisher_PublishDeliversBodyAndContextHeaders(t *testing.T) {
	pub, err := rabbitmq.NewPublisher(amqpURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	ex, q := uniq("ex.pub"), uniq("q.pub")
	_, ch := rawChannel(t)
	declareBoundQueue(t, ch, ex, q, "evt.pub.#")

	ctx := context.WithValue(context.Background(), rabbitmq.Key(rabbitmq.HeaderCorrelationID), "corr-1")
	ctx = context.WithValue(ctx, rabbitmq.Key(rabbitmq.HeaderUserID), "user-1")
	ctx = context.WithValue(ctx, rabbitmq.Key(rabbitmq.HeaderAuthorization), "Bearer tok")

	require.NoError(t, pub.Publish(ctx, ex, "evt.pub.created", map[string]string{"id": "42"}))

	d := receive(t, ch, q)
	assert.Equal(t, "evt.pub.created", d.RoutingKey)
	assert.Equal(t, "application/json", d.ContentType)
	assert.JSONEq(t, `{"id":"42"}`, string(d.Body))
	assert.Equal(t, "corr-1", d.CorrelationId, "AMQP correlation id mirrors the context correlation id")
	assert.Equal(t, "corr-1", d.Headers[rabbitmq.HeaderCorrelationID])
	assert.Equal(t, "user-1", d.Headers[rabbitmq.HeaderUserID])
	assert.Equal(t, "Bearer tok", d.Headers[rabbitmq.HeaderAuthorization])
}

// The consumer stores a received X-User-ID under ContextKeyUserID; a handler that
// publishes with that context must carry the user on (the events hub routes on it).
func TestPublisher_PublishPropagatesTypedContextUserID(t *testing.T) {
	pub, err := rabbitmq.NewPublisher(amqpURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	ex, q := uniq("ex.pubuid"), uniq("q.pubuid")
	_, ch := rawChannel(t)
	declareBoundQueue(t, ch, ex, q, "evt.pubuid.#")

	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "sub-typed")
	require.NoError(t, pub.Publish(ctx, ex, "evt.pubuid.created", map[string]string{"id": "1"}))

	d := receive(t, ch, q)
	assert.Equal(t, "sub-typed", d.Headers[rabbitmq.HeaderUserID])
}

func TestPublisher_PublishToQueueUsesDefaultExchange(t *testing.T) {
	pub, err := rabbitmq.NewPublisher(amqpURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	q := uniq("q.direct")
	_, ch := rawChannel(t)
	_, err = ch.QueueDeclare(q, false, true, false, false, nil)
	require.NoError(t, err)

	ctx := context.WithValue(context.Background(), rabbitmq.Key(rabbitmq.HeaderUserID), "u-9")
	require.NoError(t, pub.PublishToQueue(ctx, q, "explicit-corr", []int{1, 2}))

	d := receive(t, ch, q)
	assert.Equal(t, "explicit-corr", d.CorrelationId)
	assert.JSONEq(t, `[1,2]`, string(d.Body))
	assert.Equal(t, "u-9", d.Headers[rabbitmq.HeaderUserID])
}

func TestPublisher_DeclareTopicExchange(t *testing.T) {
	pub, err := rabbitmq.NewPublisher(amqpURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	_, ch := rawChannel(t)

	ex := uniq("ex.declare")
	require.NoError(t, pub.DeclareTopicExchange(ex, true, false, false, false))
	// The exchange now exists with the topic type: a passive declare on another channel succeeds.
	require.NoError(t, ch.ExchangeDeclarePassive(ex, "topic", true, false, false, false, nil))

	t.Run("redeclare with different durability is rejected", func(t *testing.T) {
		pub2, err := rabbitmq.NewPublisher(amqpURL)
		require.NoError(t, err)
		defer func() { _ = pub2.Close() }()
		assert.Error(t, pub2.DeclareTopicExchange(ex, false, false, false, false))
	})

	t.Run("passive mode only checks existence", func(t *testing.T) {
		t.Setenv("RABBITMQ_PASSIVE_DECLARE", "true")
		pub2, err := rabbitmq.NewPublisher(amqpURL)
		require.NoError(t, err)
		defer func() { _ = pub2.Close() }()

		require.NoError(t, pub2.DeclareTopicExchange(ex, true, false, false, false))
		assert.Error(t, pub2.DeclareTopicExchange(uniq("ex.missing"), true, false, false, false),
			"passive declare must not create a missing exchange")
	})
}

func TestPublisher_MarshalErrors(t *testing.T) {
	pub, err := rabbitmq.NewPublisher(amqpURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	unmarshalable := make(chan int)

	err = pub.Publish(context.Background(), "ex", "key", unmarshalable)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to marshal body")

	err = pub.PublishToQueue(context.Background(), "q", "c", unmarshalable)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to marshal body")
}

func TestPublisher_PublishAfterCloseFails(t *testing.T) {
	pub, err := rabbitmq.NewPublisher(amqpURL)
	require.NoError(t, err)
	require.NoError(t, pub.Close())

	assert.Error(t, pub.Publish(context.Background(), "ex", "key", "x"))
	assert.Error(t, pub.PublishToQueue(context.Background(), "q", "c", "x"))
	assert.NoError(t, pub.Close(), "closing twice is idempotent: an already-closed connection is not a failure")
}

func TestNewPublisher_ConnectionErrors(t *testing.T) {
	t.Run("broker unreachable", func(t *testing.T) {
		pub, err := rabbitmq.NewPublisher(unconnectedURL)
		require.Error(t, err)
		assert.Nil(t, pub)
		assert.Contains(t, err.Error(), "failed to connect")
	})

	t.Run("channel cannot be opened", func(t *testing.T) {
		_, err := rabbitmq.NewPublisherWithConnection(closedConn(t))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to open channel")
	})

	t.Run("dialed connection is closed when the channel cannot be opened", func(t *testing.T) {
		var dialed *amqp.Connection
		dial := func(string) (*amqp.Connection, error) {
			dialed = closedConn(t)
			return dialed, nil
		}
		pub, err := rabbitmq.NewPublisherDial(dial, amqpURL)
		require.Error(t, err)
		assert.Nil(t, pub)
		assert.True(t, dialed.IsClosed())
	})

	t.Run("dialer error is wrapped", func(t *testing.T) {
		boom := errors.New("boom")
		_, err := rabbitmq.NewPublisherDial(func(string) (*amqp.Connection, error) { return nil, boom }, "x")
		assert.ErrorIs(t, err, boom)
	})
}

func TestPublisher_SharedConnectionStaysOpenOnPublisherUse(t *testing.T) {
	conn, _ := rawChannel(t)
	pub, err := rabbitmq.NewPublisherWithConnection(conn)
	require.NoError(t, err)

	body, _ := json.Marshal("x")
	require.NoError(t, pub.PublishToQueue(context.Background(), uniq("q.nowhere"), "c", string(body)))
	assert.False(t, conn.IsClosed())
}

// A Close with nothing stalled must be the graceful connection.close/close-ok handshake: it
// returns nil quickly (well inside closeTimeout) and the connection reports a client-initiated
// close (NotifyClose delivers no *amqp.Error).
func TestPublisher_CloseWithoutStalledPublishIsGraceful(t *testing.T) {
	conn, err := amqp.Dial(amqpURL)
	require.NoError(t, err)
	closed := conn.NotifyClose(make(chan *amqp.Error, 1))

	pub, err := rabbitmq.NewPublisherWithConnection(conn)
	require.NoError(t, err)
	q := uniq("q.graceful")
	_, ch := rawChannel(t)
	_, err = ch.QueueDeclare(q, false, true, false, false, nil)
	require.NoError(t, err)
	require.NoError(t, pub.Publish(context.Background(), "", q, map[string]string{"k": "v"}))

	start := time.Now()
	require.NoError(t, pub.Close())
	assert.Less(t, time.Since(start), time.Second, "a graceful close must not wait out the 2s deadline")
	assert.True(t, conn.IsClosed())

	select {
	case e, ok := <-closed:
		assert.False(t, ok, "closed channel without an error value means close-ok, got %v", e)
	case <-time.After(waitFor):
		t.Fatal("connection never reported closing")
	}
}
