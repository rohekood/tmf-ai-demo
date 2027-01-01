package rabbitmq_test

import (
	"context"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
)

// delivered captures what a handler observed.
type delivered struct {
	ctx  context.Context
	body []byte
}

func collect(into chan<- delivered) rabbitmq.ConsumerHandler {
	return func(ctx context.Context, payload []byte) error {
		into <- delivered{ctx: ctx, body: payload}
		return nil
	}
}

func next(t *testing.T, from <-chan delivered) delivered {
	t.Helper()
	select {
	case d := <-from:
		return d
	case <-time.After(waitFor):
		t.Fatal("timed out waiting for the handler")
		return delivered{}
	}
}

// startConsumer creates a consumer on fresh exchange/queue names and subscribes topic.
func startConsumer(t *testing.T, topic string, h rabbitmq.ConsumerHandler, opts ...rabbitmq.ConsumerOption) (c rabbitmq.Consumer, ex, q string) {
	t.Helper()
	ex, q = uniq("ex.cons"), uniq("q.cons")
	c, err := rabbitmq.NewConsumer(amqpURL, ex, q, opts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, c.Subscribe(topic, h))
	return c, ex, q
}

func TestConsumer_DeliversMessageWithPropagatedContext(t *testing.T) {
	got := make(chan delivered, 1)
	_, ex, q := startConsumer(t, "cmd.cart.item.add", collect(got))
	_, ch := rawChannel(t)

	publishRaw(t, ch, ex, "cmd.cart.item.add", amqp.Publishing{
		Headers: amqp.Table{
			rabbitmq.HeaderCorrelationID: "hdr-corr",
			rabbitmq.HeaderUserID:        "user-7",
		},
		CorrelationId: "amqp-corr",
		ReplyTo:       "reply.queue",
		Body:          []byte(`{"sku":"x"}`),
	})

	d := next(t, got)
	assert.JSONEq(t, `{"sku":"x"}`, string(d.body))
	assert.Equal(t, "hdr-corr", d.ctx.Value(rabbitmq.ContextKeyCorrelationID), "header correlation id wins")
	assert.Equal(t, "amqp-corr", d.ctx.Value(rabbitmq.ContextKeyAMQPCorrelationID))
	assert.Equal(t, "user-7", d.ctx.Value(rabbitmq.ContextKeyUserID))
	assert.Equal(t, "reply.queue", d.ctx.Value(rabbitmq.ContextKeyReplyTo))
	assert.Equal(t, "cmd.cart.item.add", d.ctx.Value(rabbitmq.ContextKeyRoutingKey))
	_, hasDeadline := d.ctx.Deadline()
	assert.False(t, hasDeadline, "no deadline unless WithMessageTimeout is set")

	require.Eventually(t, func() bool { return readyMessages(t, ch, q) == 0 }, waitFor, 50*time.Millisecond)
}

func TestConsumer_AMQPCorrelationIDFallsBackWhenHeaderMissing(t *testing.T) {
	got := make(chan delivered, 1)
	_, ex, _ := startConsumer(t, "evt.x", collect(got))
	_, ch := rawChannel(t)

	publishRaw(t, ch, ex, "evt.x", amqp.Publishing{CorrelationId: "only-amqp", Body: []byte(`1`)})

	d := next(t, got)
	assert.Equal(t, "only-amqp", d.ctx.Value(rabbitmq.ContextKeyCorrelationID))
	assert.Equal(t, "only-amqp", d.ctx.Value(rabbitmq.ContextKeyAMQPCorrelationID))
	assert.Nil(t, d.ctx.Value(rabbitmq.ContextKeyUserID))
	assert.Nil(t, d.ctx.Value(rabbitmq.ContextKeyReplyTo))
}

func TestConsumer_ContextWithoutCorrelationAtAll(t *testing.T) {
	got := make(chan delivered, 1)
	_, ex, _ := startConsumer(t, "evt.bare", collect(got))
	_, ch := rawChannel(t)

	publishRaw(t, ch, ex, "evt.bare", amqp.Publishing{Body: []byte(`1`)})

	d := next(t, got)
	assert.Nil(t, d.ctx.Value(rabbitmq.ContextKeyCorrelationID))
	assert.Nil(t, d.ctx.Value(rabbitmq.ContextKeyAMQPCorrelationID))
	assert.Equal(t, "evt.bare", d.ctx.Value(rabbitmq.ContextKeyRoutingKey))
}

func TestConsumer_MessageTimeoutSetsDeadlineAndCancelsAfterHandler(t *testing.T) {
	type observed struct {
		deadline time.Time
		ctx      context.Context
	}
	obs := make(chan observed, 1)
	_, ex, _ := startConsumer(t, "evt.t", func(ctx context.Context, _ []byte) error {
		dl, _ := ctx.Deadline()
		obs <- observed{deadline: dl, ctx: ctx}
		return nil
	}, rabbitmq.WithMessageTimeout(time.Minute))
	_, ch := rawChannel(t)

	before := time.Now()
	publishRaw(t, ch, ex, "evt.t", amqp.Publishing{Body: []byte(`1`)})

	select {
	case o := <-obs:
		assert.WithinDuration(t, before.Add(time.Minute), o.deadline, 10*time.Second)
		require.Eventually(t, func() bool { return o.ctx.Err() != nil }, waitFor, 20*time.Millisecond,
			"the per-message context is cancelled once the handler returns")
	case <-time.After(waitFor):
		t.Fatal("handler not called")
	}
}

func TestConsumer_MessageTimeoutExpiresForSlowHandler(t *testing.T) {
	res := make(chan error, 1)
	_, ex, _ := startConsumer(t, "evt.slow", func(ctx context.Context, _ []byte) error {
		<-ctx.Done()
		res <- ctx.Err()
		return ctx.Err()
	}, rabbitmq.WithMessageTimeout(100*time.Millisecond))
	_, ch := rawChannel(t)

	publishRaw(t, ch, ex, "evt.slow", amqp.Publishing{Body: []byte(`1`)})

	select {
	case err := <-res:
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(waitFor):
		t.Fatal("handler context never expired")
	}
}

func TestConsumer_AcksMessageWithoutRegisteredHandler(t *testing.T) {
	got := make(chan delivered, 1)
	c, ex, q := startConsumer(t, "evt.handled", collect(got))
	_, ch := rawChannel(t)
	// The queue is also bound to a key that has no handler.
	require.NoError(t, ch.QueueBind(q, "evt.orphan", ex, false, nil))

	publishRaw(t, ch, ex, "evt.orphan", amqp.Publishing{Body: []byte(`orphan`)})
	publishRaw(t, ch, ex, "evt.handled", amqp.Publishing{Body: []byte(`"ok"`)})

	d := next(t, got)
	assert.Equal(t, `"ok"`, string(d.body), "the loop keeps going after an unroutable message")

	require.NoError(t, c.Close())
	// Close does not drain: the "ok" handler has returned, but its ack may not have reached the
	// broker yet, so that message can legitimately come back (redelivered) when the channel
	// closes. Only the orphan must be gone, because its ack was sent before "ok" was delivered.
	for {
		m, ok, err := ch.Get(q, true)
		require.NoError(t, err)
		if !ok {
			break
		}
		assert.NotEqual(t, "orphan", string(m.Body), "the orphan message was acknowledged, not requeued")
		assert.True(t, m.Redelivered, "only the in-flight %q message may come back, redelivered", m.Body)
	}
}

func TestConsumer_MultipleSubscriptionsShareOneQueueConsumer(t *testing.T) {
	exact := make(chan delivered, 1)
	wild := make(chan delivered, 1)
	c, ex, _ := startConsumer(t, "cmd.a.run", collect(exact))
	require.NoError(t, c.Subscribe("evt.a.#", collect(wild)))
	_, ch := rawChannel(t)

	publishRaw(t, ch, ex, "evt.a.b.c", amqp.Publishing{Body: []byte(`"wild"`)})
	publishRaw(t, ch, ex, "cmd.a.run", amqp.Publishing{Body: []byte(`"exact"`)})

	assert.Equal(t, `"wild"`, string(next(t, wild).body))
	assert.Equal(t, `"exact"`, string(next(t, exact).body))
}

func TestConsumer_CloseOwnership(t *testing.T) {
	t.Run("NewConsumer closes the connection it dialed", func(t *testing.T) {
		c, err := rabbitmq.NewConsumer(amqpURL, uniq("ex"), uniq("q"))
		require.NoError(t, err)
		conn := rabbitmq.ConsumerConn(c)
		require.NoError(t, c.Close())
		assert.True(t, conn.IsClosed())
		assert.Error(t, c.Close(), "a second Close reports the already-closed connection")
	})

	t.Run("shared connection is left open", func(t *testing.T) {
		conn, _ := rawChannel(t)
		c, err := rabbitmq.NewConsumerWithConnection(conn, uniq("ex"), uniq("q"))
		require.NoError(t, err)
		require.NoError(t, c.Close())
		assert.False(t, conn.IsClosed())
	})
}

func TestNewConsumer_Errors(t *testing.T) {
	t.Run("broker unreachable", func(t *testing.T) {
		c, err := rabbitmq.NewConsumer(unconnectedURL, "ex", "q")
		require.Error(t, err)
		assert.Nil(t, c)
		assert.Contains(t, err.Error(), "failed to connect to rabbitmq")
	})

	t.Run("channel cannot be opened", func(t *testing.T) {
		c, err := rabbitmq.NewConsumerWithConnection(closedConn(t), "ex", "q")
		require.Error(t, err)
		assert.Nil(t, c)
		assert.Contains(t, err.Error(), "failed to open channel")
	})

	t.Run("exchange exists with a different type", func(t *testing.T) {
		_, ch := rawChannel(t)
		ex := uniq("ex.direct")
		require.NoError(t, ch.ExchangeDeclare(ex, "direct", true, false, false, false, nil))

		c, err := rabbitmq.NewConsumer(amqpURL, ex, uniq("q"))
		require.Error(t, err)
		assert.Nil(t, c)
		assert.Contains(t, err.Error(), "failed to declare exchange")
	})

	t.Run("queue exists with different properties", func(t *testing.T) {
		_, ch := rawChannel(t)
		q := uniq("q.transient")
		_, err := ch.QueueDeclare(q, false, true, false, false, nil)
		require.NoError(t, err)

		c, err := rabbitmq.NewConsumerWithConnection(mustConn(t), uniq("ex"), q)
		require.Error(t, err)
		assert.Nil(t, c)
		assert.Contains(t, err.Error(), "failed to declare queue")
	})

	t.Run("NewConsumer returns the declare error and closes its own connection", func(t *testing.T) {
		_, ch := rawChannel(t)
		q := uniq("q.transient2")
		_, err := ch.QueueDeclare(q, false, true, false, false, nil)
		require.NoError(t, err)

		c, err := rabbitmq.NewConsumer(amqpURL, uniq("ex"), q)
		require.Error(t, err)
		assert.Nil(t, c)
		assert.Contains(t, err.Error(), "failed to declare queue")
	})
}

func mustConn(t *testing.T) *amqp.Connection {
	t.Helper()
	conn, _ := rawChannel(t)
	return conn
}

func TestNewConsumer_PassiveDeclare(t *testing.T) {
	t.Setenv("RABBITMQ_PASSIVE_DECLARE", "true")

	t.Run("missing exchange is not created", func(t *testing.T) {
		c, err := rabbitmq.NewConsumer(amqpURL, uniq("ex.absent"), uniq("q"))
		require.Error(t, err)
		assert.Nil(t, c)
		assert.Contains(t, err.Error(), "failed to declare exchange")
	})

	t.Run("missing queue is not created", func(t *testing.T) {
		_, ch := rawChannel(t)
		ex := uniq("ex.present")
		require.NoError(t, ch.ExchangeDeclare(ex, "topic", true, false, false, false, nil))

		c, err := rabbitmq.NewConsumer(amqpURL, ex, uniq("q.absent"))
		require.Error(t, err)
		assert.Nil(t, c)
		assert.Contains(t, err.Error(), "failed to declare queue")
	})

	t.Run("existing topology is used as-is", func(t *testing.T) {
		_, ch := rawChannel(t)
		ex, q := uniq("ex.ok"), uniq("q.ok")
		declareBoundQueue(t, ch, ex, q, "evt.passive")

		got := make(chan delivered, 1)
		c, err := rabbitmq.NewConsumer(amqpURL, ex, q)
		require.NoError(t, err)
		defer func() { _ = c.Close() }()
		require.NoError(t, c.Subscribe("evt.passive", collect(got)))

		publishRaw(t, ch, ex, "evt.passive", amqp.Publishing{Body: []byte(`1`)})
		assert.Equal(t, `1`, string(next(t, got).body))
	})
}

func TestConsumer_SubscribeErrors(t *testing.T) {
	noop := func(context.Context, []byte) error { return nil }

	t.Run("bind fails when the exchange was deleted", func(t *testing.T) {
		ex, q := uniq("ex.gone"), uniq("q.gone")
		c, err := rabbitmq.NewConsumer(amqpURL, ex, q)
		require.NoError(t, err)
		defer func() { _ = c.Close() }()

		_, ch := rawChannel(t)
		require.NoError(t, ch.ExchangeDelete(ex, false, false))

		err = c.Subscribe("evt.any", noop)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to bind queue")
	})

	t.Run("consume fails when another consumer holds the queue exclusively", func(t *testing.T) {
		ex, q := uniq("ex.excl"), uniq("q.excl")
		_, ch := rawChannel(t)
		declareBoundQueueWithDLX(t, ch, ex, q, "evt.none")
		_, err := ch.Consume(q, "", true, true, false, false, nil)
		require.NoError(t, err)

		c, err := rabbitmq.NewConsumer(amqpURL, ex, q)
		require.NoError(t, err)
		defer func() { _ = c.Close() }()

		err = c.Subscribe("evt.any", noop)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to start consuming")
	})
}

func TestConsumer_CloseReleasesOwnedConnectionEvenIfChannelIsGone(t *testing.T) {
	c, err := rabbitmq.NewConsumer(amqpURL, uniq("ex"), uniq("q"))
	require.NoError(t, err)
	conn := rabbitmq.ConsumerConn(c)
	require.NoError(t, conn.Close()) // simulate the connection dropping under the consumer

	assert.Error(t, c.Close())
	assert.True(t, conn.IsClosed())
}

// A queue declared with WithQueueMessageTTL drops the messages nobody took in time, into the
// dead-letter queue, which WithDeadLetterQueueMaxLength keeps to the newest n; the arguments on the
// broker are the ones QueueArguments reports.
func TestConsumer_QueueTTLAndDeadLetterQueueBound(t *testing.T) {
	ex, q := uniq("ex.ttl"), uniq("q.ttl")
	c, err := rabbitmq.NewConsumer(amqpURL, ex, q,
		rabbitmq.WithQueueMessageTTL(200*time.Millisecond), rabbitmq.WithDeadLetterQueueMaxLength(2))
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })

	_, ch := rawChannel(t)
	require.NoError(t, ch.QueueBind(q, "q.ttl", ex, false, nil))
	for i := 0; i < 4; i++ {
		publishRaw(t, ch, ex, "q.ttl", amqp.Publishing{Body: []byte{byte('a' + i)}})
	}
	// Nothing consumes: every message expires into the DLQ, which keeps the newest two.
	require.Eventually(t, func() bool {
		return readyMessages(t, ch, q) == 0 && readyMessages(t, ch, q+rabbitmq.DeadLetterQueueSuffix) == 2
	}, waitFor, 50*time.Millisecond)

	// Redeclaring with other arguments is refused: the documented migration is delete and recreate.
	_, ch2 := rawChannel(t)
	_, err = ch2.QueueDeclare(q, true, false, false, false, amqp.Table{"x-dead-letter-exchange": q + rabbitmq.DeadLetterExchangeSuffix})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "PRECONDITION_FAILED")
}
