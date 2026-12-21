package rabbitmq_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
)

func TestNewRPCClient_ConnectErrors(t *testing.T) {
	t.Run("broker unreachable", func(t *testing.T) {
		c, err := rabbitmq.NewRPCClient(unconnectedURL)
		require.Error(t, err)
		assert.Nil(t, c)
		assert.Contains(t, err.Error(), "failed to connect")
	})

	t.Run("channel pool cannot be built", func(t *testing.T) {
		// Two channels are allowed but the pool wants three: the opened ones must be released.
		c, err := rabbitmq.NewRPCClient(amqpURL,
			rabbitmq.WithPoolSize(3), rabbitmq.WithDialer(limitedDialer(2)))
		require.Error(t, err)
		assert.Nil(t, c)
		assert.Contains(t, err.Error(), "failed to create channel pool")
	})

	t.Run("consumer channel cannot be opened", func(t *testing.T) {
		c, err := rabbitmq.NewRPCClient(amqpURL,
			rabbitmq.WithPoolSize(2), rabbitmq.WithDialer(limitedDialer(2)))
		require.Error(t, err)
		assert.Nil(t, c)
		assert.Contains(t, err.Error(), "failed to open consumer channel")
	})

	t.Run("named reply queue must already exist", func(t *testing.T) {
		c, err := rabbitmq.NewRPCClient(amqpURL, rabbitmq.WithReplyQueue(uniq("q.no.such.reply")))
		require.Error(t, err)
		assert.Nil(t, c)
		assert.Contains(t, err.Error(), "failed to start consumer")
	})
}

func TestNewChannelPool_ClosedConnection(t *testing.T) {
	p, err := rabbitmq.NewChannelPool(closedConn(t), 2)
	require.Error(t, err)
	assert.Nil(t, p)
	assert.Contains(t, err.Error(), "failed to open channel 1/2")
}

func TestChannelPool_AcquireReleaseSemantics(t *testing.T) {
	conn, _ := rawChannel(t)
	p, err := rabbitmq.NewChannelPool(conn, 1)
	require.NoError(t, err)

	ch, err := p.Acquire(context.Background())
	require.NoError(t, err)

	t.Run("empty pool blocks until the context ends", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_, err := p.Acquire(ctx)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("release into a full pool closes the surplus channel", func(t *testing.T) {
		p.Release(ch) // fills the pool
		extra, err := conn.Channel()
		require.NoError(t, err)
		p.Release(extra)
		assert.True(t, extra.IsClosed())
		assert.False(t, ch.IsClosed())
	})
}

func TestRPCClient_RequestToExchange(t *testing.T) {
	client, err := rabbitmq.NewRPCClient(amqpURL)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	ex, q := uniq("ex.rte"), uniq("q.rte")
	conn, ch := rawChannel(t)
	_ = conn
	declareBoundQueue(t, ch, ex, q, "cmd.echo")
	msgs, err := ch.Consume(q, "", true, false, false, false, nil)
	require.NoError(t, err)
	go func() {
		for d := range msgs {
			_ = ch.PublishWithContext(context.Background(), "", d.ReplyTo, false, false,
				amqp.Publishing{CorrelationId: d.CorrelationId, Body: d.Body})
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), waitFor)
	defer cancel()
	resp, err := client.RequestToExchange(ctx, ex, "cmd.echo", map[string]int{"n": 1})
	require.NoError(t, err)
	assert.JSONEq(t, `{"n":1}`, string(resp))
}

func TestRPCClient_NamedReplyQueue(t *testing.T) {
	replyQ, reqQ := uniq("q.reply"), uniq("q.req")
	_, ch := rawChannel(t)
	_, err := ch.QueueDeclare(replyQ, false, true, false, false, nil)
	require.NoError(t, err)
	_, err = ch.QueueDeclare(reqQ, false, true, false, false, nil)
	require.NoError(t, err)

	msgs, err := ch.Consume(reqQ, "", true, false, false, false, nil)
	require.NoError(t, err)
	replyTos := make(chan string, 1)
	go func() {
		for d := range msgs {
			replyTos <- d.ReplyTo
			_ = ch.PublishWithContext(context.Background(), "", d.ReplyTo, false, false,
				amqp.Publishing{CorrelationId: d.CorrelationId, Body: []byte(`"pong"`)})
		}
	}()

	client, err := rabbitmq.NewRPCClient(amqpURL, rabbitmq.WithReplyQueue(replyQ))
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	assert.Equal(t, replyQ, client.ReplyQueue())

	ctx, cancel := context.WithTimeout(context.Background(), waitFor)
	defer cancel()
	resp, err := client.Request(ctx, reqQ, "ping")
	require.NoError(t, err)
	assert.Equal(t, `"pong"`, string(resp))
	assert.Equal(t, replyQ, <-replyTos)
}

func TestRPCClient_PublishFireAndForget(t *testing.T) {
	client, err := rabbitmq.NewRPCClient(amqpURL, rabbitmq.WithPoolSize(2))
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	ex, q := uniq("ex.faf"), uniq("q.faf")
	_, ch := rawChannel(t)
	declareBoundQueue(t, ch, ex, q, "evt.faf.#")
	msgs, err := ch.Consume(q, "", true, false, false, false, nil)
	require.NoError(t, err)

	ctx := context.WithValue(context.Background(), rabbitmq.Key(rabbitmq.HeaderCorrelationID), "c-1")
	require.NoError(t, client.Publish(ctx, ex, "evt.faf.one", map[string]string{"a": "b"}))
	require.NoError(t, client.PublishWithHeaders(ctx, ex, "evt.faf.two", "x", map[string]any{"X-Extra": "yes"}))

	got := map[string]amqp.Delivery{}
	for i := 0; i < 2; i++ {
		select {
		case d := <-msgs:
			got[d.RoutingKey] = d
		case <-time.After(waitFor):
			t.Fatal("timed out waiting for published messages")
		}
	}
	one, two := got["evt.faf.one"], got["evt.faf.two"]
	assert.JSONEq(t, `{"a":"b"}`, string(one.Body))
	assert.Equal(t, "c-1", one.Headers[rabbitmq.HeaderCorrelationID])
	assert.Equal(t, `"x"`, string(two.Body))
	assert.Equal(t, "yes", two.Headers["X-Extra"])
	assert.Equal(t, "c-1", two.Headers[rabbitmq.HeaderCorrelationID], "context headers are kept alongside custom ones")
}

func TestRPCClient_PublishErrors(t *testing.T) {
	t.Run("unmarshalable payload", func(t *testing.T) {
		client, err := rabbitmq.NewRPCClient(amqpURL)
		require.NoError(t, err)
		defer func() { _ = client.Close() }()

		err = client.Publish(context.Background(), "", "k", make(chan int))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to marshal")

		_, err = client.Request(context.Background(), "k", make(chan int))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to marshal")
	})

	t.Run("pool exhausted until the context ends", func(t *testing.T) {
		client, err := rabbitmq.NewRPCClient(amqpURL, rabbitmq.WithPoolSize(1))
		require.NoError(t, err)
		defer func() { _ = client.Close() }()

		held, err := client.PoolAcquire(context.Background())
		require.NoError(t, err)
		defer client.PoolRelease(held)

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		err = client.Publish(ctx, "", "k", "x")
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("pooled channel is broken", func(t *testing.T) {
		client, err := rabbitmq.NewRPCClient(amqpURL, rabbitmq.WithPoolSize(1))
		require.NoError(t, err)
		defer func() { _ = client.Close() }()

		ch, err := client.PoolAcquire(context.Background())
		require.NoError(t, err)
		require.NoError(t, ch.Close())
		client.PoolRelease(ch)

		err = client.Publish(context.Background(), "", "k", "x")
		assert.ErrorIs(t, err, amqp.ErrClosed)
	})

	t.Run("request on a closed consumer channel", func(t *testing.T) {
		client, err := rabbitmq.NewRPCClient(amqpURL)
		require.NoError(t, err)
		defer func() { _ = client.Close() }()
		require.NoError(t, client.ConsumerChannel().Close())

		_, err = client.Request(context.Background(), "k", "x")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to publish request")
		assert.ErrorIs(t, err, amqp.ErrClosed)
	})
}

func TestRPCClient_CloseSemantics(t *testing.T) {
	t.Run("Done is closed by Close and Close is idempotent for the signal", func(t *testing.T) {
		client, err := rabbitmq.NewRPCClient(amqpURL)
		require.NoError(t, err)

		select {
		case <-client.Done():
			t.Fatal("Done must stay open while the client is running")
		default:
		}
		require.NoError(t, client.Close())
		select {
		case <-client.Done():
		case <-time.After(waitFor):
			t.Fatal("Done not closed")
		}
		assert.NoError(t, client.Close(), "second Close must not report the already-closed connection")
	})

	t.Run("client that never connected closes cleanly", func(t *testing.T) {
		assert.NoError(t, rabbitmq.NewBareRPCClient().Close())
	})

	t.Run("connect after Close is refused and leaks nothing", func(t *testing.T) {
		client, err := rabbitmq.NewRPCClient(amqpURL)
		require.NoError(t, err)
		require.NoError(t, client.Close())

		err = client.Connect()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "client closed")
	})
}

// countingDialer dials the real broker; the nth..(n+failures-1)th call (1-based) fails instead.
type countingDialer struct {
	calls      atomic.Int32
	failFrom   int32
	failUntil  int32 // exclusive; 0 means never recover
	failureErr error
}

func (d *countingDialer) dial(url string) (*amqp.Connection, error) {
	n := d.calls.Add(1)
	if n >= d.failFrom && (d.failUntil == 0 || n < d.failUntil) {
		return nil, d.failureErr
	}
	return amqp.Dial(url)
}

func requestEventuallySucceeds(t *testing.T, client *rabbitmq.RPCClient, q string, within time.Duration) {
	t.Helper()
	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		_, err := client.Request(ctx, q, map[string]string{})
		return err == nil
	}, within, 250*time.Millisecond)
}

func TestRPCClient_ReconnectRetriesWithBackoffUntilBrokerReachable(t *testing.T) {
	d := &countingDialer{failFrom: 2, failUntil: 3, failureErr: errors.New("broker down")}
	client, err := rabbitmq.NewRPCClient(amqpURL, rabbitmq.WithDialer(d.dial))
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	q, respConn, respCh := startEchoResponder(t)
	defer func() { _ = respConn.Close(); _ = respCh.Close() }()

	require.NoError(t, client.Connection().Close())

	requestEventuallySucceeds(t, client, q, 15*time.Second)
	assert.EqualValues(t, 3, d.calls.Load(), "initial dial, one failed redial, one successful redial")
}

func TestRPCClient_ConsumerChannelLossTriggersReconnect(t *testing.T) {
	client, err := rabbitmq.NewRPCClient(amqpURL)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	q, respConn, respCh := startEchoResponder(t)
	defer func() { _ = respConn.Close(); _ = respCh.Close() }()

	oldConn := client.Connection()

	// A broker-side channel error (consuming from a queue that is not there) closes the
	// consumer channel while the connection stays up.
	_, err = client.ConsumerChannel().QueueDeclarePassive(uniq("q.missing"), true, false, false, false, nil)
	require.Error(t, err)

	require.Eventually(t, func() bool { return client.Connection() != oldConn }, 10*time.Second, 100*time.Millisecond,
		"a lost consumer channel must be rebuilt on a fresh connection")
	requestEventuallySucceeds(t, client, q, 10*time.Second)
}

func TestRPCClient_ConsumerChannelLossClosesStaleConnection(t *testing.T) {
	client, err := rabbitmq.NewRPCClient(amqpURL)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	oldConn := client.Connection()

	// Only the consumer channel dies; the connection itself stays open.
	_, err = client.ConsumerChannel().QueueDeclarePassive(uniq("q.missing"), true, false, false, false, nil)
	require.Error(t, err)
	require.False(t, oldConn.IsClosed(), "precondition: the connection survives a channel error")

	require.Eventually(t, func() bool { return client.Connection() != oldConn }, 10*time.Second, 50*time.Millisecond)
	assert.Eventually(t, oldConn.IsClosed, 5*time.Second, 50*time.Millisecond,
		"the superseded connection must be closed, not leaked")
}

func TestRPCClient_CloseDuringReconnectStopsRedialing(t *testing.T) {
	d := &countingDialer{failFrom: 2, failureErr: errors.New("broker down")}
	client, err := rabbitmq.NewRPCClient(amqpURL, rabbitmq.WithDialer(d.dial))
	require.NoError(t, err)

	require.NoError(t, client.Connection().Close())

	// First redial happens after 500ms and fails; the next one would follow after ~1s more.
	require.Eventually(t, func() bool { return d.calls.Load() == 2 }, 3*time.Second, 20*time.Millisecond)
	assert.NoError(t, client.Close(), "Close during backoff must ignore ErrClosed from the stale connection")

	// Absence check, so it cannot be polled: wait longer than the next backoff step (~1s) and
	// prove nothing redialed. A shorter wait could pass vacuously.
	time.Sleep(1500 * time.Millisecond)
	assert.EqualValues(t, 2, d.calls.Load(), "no redial attempts after Close")
}

func TestRPCClient_UnsolicitedReplyIsIgnored(t *testing.T) {
	client, err := rabbitmq.NewRPCClient(amqpURL)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	// Responder that first sends a reply nobody is waiting for, then the real one.
	_, ch := rawChannel(t)
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	msgs, err := ch.Consume(q.Name, "", true, false, false, false, nil)
	require.NoError(t, err)
	go func() {
		for d := range msgs {
			_ = ch.PublishWithContext(context.Background(), "", d.ReplyTo, false, false,
				amqp.Publishing{CorrelationId: "stale-correlation-id", Body: []byte(`"stale"`)})
			_ = ch.PublishWithContext(context.Background(), "", d.ReplyTo, false, false,
				amqp.Publishing{CorrelationId: d.CorrelationId, Body: []byte(`"real"`)})
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), waitFor)
	defer cancel()
	resp, err := client.Request(ctx, q.Name, "x")
	require.NoError(t, err)
	assert.Equal(t, `"real"`, string(resp))

	resp, err = client.Request(ctx, q.Name, "y")
	require.NoError(t, err, "the client keeps working after dropping a stale reply")
	assert.Equal(t, `"real"`, string(resp))
}

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestRPCClient_ReconnectLogsCloseError(t *testing.T) {
	var sink syncBuffer
	logger := slog.New(slog.NewTextHandler(&sink, &slog.HandlerOptions{Level: slog.LevelWarn}))
	client, err := rabbitmq.NewRPCClient(amqpURL, rabbitmq.WithLogger(logger))
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	oldConn := client.Connection()
	// A broker-side channel error yields a non-nil close error on the consumer channel.
	_, err = client.ConsumerChannel().QueueDeclarePassive(uniq("q.missing"), true, false, false, false, nil)
	require.Error(t, err)

	require.Eventually(t, func() bool { return client.Connection() != oldConn }, 10*time.Second, 50*time.Millisecond)
	out := sink.String()
	assert.Contains(t, out, "level=WARN")
	assert.Contains(t, out, "NOT_FOUND", "the amqp close error must be logged")
	assert.True(t, strings.Contains(out, "reconnect"), "log message should mention reconnecting: %s", out)
}
