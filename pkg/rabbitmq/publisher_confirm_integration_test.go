package rabbitmq_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
)

// A publish to an exchange that does not exist is closed by the broker (404); without publisher
// confirms the message vanished silently and the outbox marked it PUBLISHED.
func TestPublisher_PublishToMissingExchangeFails(t *testing.T) {
	pub, err := rabbitmq.NewPublisher(amqpURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	err = pub.Publish(context.Background(), uniq("ex.missing"), "k", "x")
	require.Error(t, err)
}

// An exchange with no matching binding drops the message; mandatory publishing makes the broker
// return it, and the publisher must surface that.
func TestPublisher_UnroutableMandatoryMessageFails(t *testing.T) {
	pub, err := rabbitmq.NewPublisher(amqpURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	ex, q := uniq("ex.unroutable"), uniq("q.unroutable")
	_, ch := rawChannel(t)
	declareBoundQueue(t, ch, ex, q, "bound.key")

	err = pub.Publish(rabbitmq.WithMandatory(context.Background()), ex, "other.key", "x")
	require.ErrorIs(t, err, rabbitmq.ErrUnroutable)

	// The channel is healthy afterwards and the stale return does not fail the next publish.
	require.NoError(t, pub.Publish(rabbitmq.WithMandatory(context.Background()), ex, "bound.key", "y"))
	assert.Equal(t, 1, receivedCount(t, ch, q))
}

// Without WithMandatory an event nobody subscribes to is dropped by the topic exchange without an
// error: that is normal publish/subscribe behaviour, and failing it would push every
// subscriber-less domain event into the outbox retry loop.
func TestPublisher_UnroutableWithoutMandatoryIsNotAnError(t *testing.T) {
	pub, err := rabbitmq.NewPublisher(amqpURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	ex, q := uniq("ex.nosub"), uniq("q.nosub")
	_, ch := rawChannel(t)
	declareBoundQueue(t, ch, ex, q, "bound.key")

	require.NoError(t, pub.Publish(context.Background(), ex, "other.key", "x"))
	assert.Zero(t, readyMessages(t, ch, q))
}

func receivedCount(t *testing.T, ch *amqp.Channel, q string) int {
	t.Helper()
	require.Eventually(t, func() bool { return readyMessages(t, ch, q) >= 1 }, waitFor, 20*time.Millisecond)
	return readyMessages(t, ch, q)
}

// A queue at its limit with overflow=reject-publish makes the broker nack the publish.
func TestPublisher_NackedPublishFails(t *testing.T) {
	pub, err := rabbitmq.NewPublisher(amqpURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	ex, q := uniq("ex.nack"), uniq("q.nack")
	_, ch := rawChannel(t)
	require.NoError(t, ch.ExchangeDeclare(ex, "topic", true, false, false, false, nil))
	_, err = ch.QueueDeclare(q, true, false, false, false, amqp.Table{"x-max-length": 1, "x-overflow": "reject-publish"})
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(q, "k", ex, false, nil))

	require.NoError(t, pub.Publish(context.Background(), ex, "k", "first"))
	err = pub.Publish(context.Background(), ex, "k", "second")
	require.ErrorIs(t, err, rabbitmq.ErrNacked)
}

// The broker closing the channel (a publish to a missing exchange) must not leave the publisher
// permanently broken: the next publish reopens the channel.
func TestPublisher_RecoversFromBrokerClosedChannel(t *testing.T) {
	pub, err := rabbitmq.NewPublisher(amqpURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	ex, q := uniq("ex.recover"), uniq("q.recover")
	_, ch := rawChannel(t)
	declareBoundQueue(t, ch, ex, q, "k")

	require.Error(t, pub.Publish(context.Background(), uniq("ex.missing"), "k", "x"))
	require.Eventually(t, func() bool { return rabbitmq.PublisherChannel(pub).IsClosed() }, waitFor, 10*time.Millisecond)

	require.NoError(t, pub.Publish(context.Background(), ex, "k", "after"))
	assert.Equal(t, "\"after\"", string(receive(t, ch, q).Body))
}

func TestPublisher_DeclareReopensClosedChannel(t *testing.T) {
	pub, err := rabbitmq.NewPublisher(amqpURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	require.Error(t, pub.Publish(context.Background(), uniq("ex.missing"), "k", "x"))
	require.NoError(t, pub.DeclareTopicExchange(uniq("ex.declare.after"), false, true, false, false))
}

// A publisher that dialled its own connection redials after the connection is lost.
func TestPublisher_ReconnectsAfterConnectionLoss(t *testing.T) {
	pub, err := rabbitmq.NewPublisher(amqpURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	ex, q := uniq("ex.reconn"), uniq("q.reconn")
	_, ch := rawChannel(t)
	declareBoundQueue(t, ch, ex, q, "k")

	old := rabbitmq.PublisherConn(pub)
	require.NoError(t, old.Close())

	require.NoError(t, pub.Publish(context.Background(), ex, "k", "after"))
	assert.NotSame(t, old, rabbitmq.PublisherConn(pub))
	assert.Equal(t, "\"after\"", string(receive(t, ch, q).Body))
}

func TestPublisher_ReconnectFailureIsReported(t *testing.T) {
	var dials atomic.Int32
	dial := func(u string) (*amqp.Connection, error) {
		if dials.Add(1) > 1 {
			return nil, errors.New("broker down")
		}
		return amqp.Dial(u)
	}
	pub, err := rabbitmq.NewPublisherDial(dial, amqpURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	require.NoError(t, rabbitmq.PublisherConn(pub).Close())
	err = pub.Publish(context.Background(), "", "k", "x")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to reconnect")
}

// A caller-supplied connection is the caller's to manage: the publisher reopens a channel on it
// but never replaces it, and reports a dead connection.
func TestPublisher_SharedConnectionLossIsReported(t *testing.T) {
	conn, _ := rawChannel(t)
	pub, err := rabbitmq.NewPublisherWithConnection(conn)
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	err = pub.Publish(context.Background(), "", "k", "x")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to open channel")
	assert.Error(t, pub.DeclareTopicExchange(uniq("ex"), false, true, false, false))
}

func TestPublisher_PublishToQueueIsConfirmedAndRecovers(t *testing.T) {
	pub, err := rabbitmq.NewPublisher(amqpURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	q := uniq("q.confirm")
	_, ch := rawChannel(t)
	_, err = ch.QueueDeclare(q, false, true, false, false, nil)
	require.NoError(t, err)

	require.Error(t, pub.Publish(context.Background(), uniq("ex.missing"), "k", "x"))
	require.NoError(t, pub.PublishToQueue(context.Background(), q, "c", "after"))
	assert.Equal(t, "\"after\"", string(receive(t, ch, q).Body))

	// Not mandatory: a reply to a queue that no longer exists is not an error.
	require.NoError(t, pub.PublishToQueue(context.Background(), uniq("q.gone"), "c", "x"))
}

// Publish on the default exchange addresses a reply queue directly (RPC replies in
// customer-management and party-management); a vanished requester must not fail the handler.
func TestPublisher_DefaultExchangeIgnoresMandatory(t *testing.T) {
	pub, err := rabbitmq.NewPublisher(amqpURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	require.NoError(t, pub.Publish(rabbitmq.WithMandatory(context.Background()), "", uniq("q.gone"), "x"))
}

func TestPublisher_CancelledContextFails(t *testing.T) {
	pub, err := rabbitmq.NewPublisher(amqpURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = pub.Publish(ctx, "", "k", "x")
	require.ErrorIs(t, err, context.Canceled)

	// The publisher recovers once the context is fine again.
	require.NoError(t, pub.PublishToQueue(context.Background(), uniq("q.none"), "c", "x"))
}

// Close racing a reconnect: the connection dialled meanwhile must not leak or be used.
func TestPublisher_CloseDuringReconnectLeavesPublisherClosed(t *testing.T) {
	var pub rabbitmq.Publisher
	var dials atomic.Int32
	var fresh *amqp.Connection
	dial := func(u string) (*amqp.Connection, error) {
		c, err := amqp.Dial(u)
		if dials.Add(1) > 1 {
			fresh = c
			_ = pub.Close()
		}
		return c, err
	}
	pub, err := rabbitmq.NewPublisherDial(dial, amqpURL)
	require.NoError(t, err)

	require.NoError(t, rabbitmq.PublisherConn(pub).Close())
	require.ErrorIs(t, pub.Publish(context.Background(), "", "k", "x"), amqp.ErrClosed)
	require.NotNil(t, fresh)
	assert.True(t, fresh.IsClosed())
}

// The connection dying between channel.open-ok and confirm.select-ok fails the reopen with a
// clear error and leaves the publisher able to retry on the next publish.
func TestPublisher_ConfirmModeFailureIsReported(t *testing.T) {
	sp := newStallProxy(t)
	pub, err := rabbitmq.NewPublisher(sp.url(t))
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	require.Error(t, pub.Publish(context.Background(), uniq("ex.missing"), "k", "x"))
	require.Eventually(t, func() bool { return rabbitmq.PublisherChannel(pub).IsClosed() }, waitFor, 10*time.Millisecond)

	sp.cutAfter.Store(2) // let channel.open-ok through, drop the connection before confirm.select-ok
	err = pub.Publish(context.Background(), "", "k", "x")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "publisher confirms")
}

// stallProxy forwards TCP to the broker and can freeze the broker->client direction, which makes
// the broker's confirm never arrive.
type stallProxy struct {
	ln    net.Listener
	stall atomic.Bool
	// cutAfter, when positive, lets that many more broker->client reads through and then drops
	// the connection.
	cutAfter atomic.Int32
}

func newStallProxy(t *testing.T) *stallProxy {
	t.Helper()
	u, err := url.Parse(amqpURL)
	require.NoError(t, err)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	sp := &stallProxy{ln: ln}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s, err := net.Dial("tcp", u.Host)
			if err != nil {
				_ = c.Close()
				continue
			}
			go func() { _, _ = io.Copy(s, c); _ = s.Close() }()
			go func() {
				buf := make([]byte, 4096)
				for {
					n, err := s.Read(buf)
					if cut := sp.cutAfter.Load(); cut > 0 {
						if sp.cutAfter.Add(-1) == 0 {
							_ = s.Close()
							_ = c.Close()
							return
						}
					}
					if n > 0 && !sp.stall.Load() {
						_, _ = c.Write(buf[:n])
					}
					if err != nil {
						_ = c.Close()
						return
					}
				}
			}()
		}
	}()
	return sp
}

func (sp *stallProxy) url(t *testing.T) string {
	t.Helper()
	u, err := url.Parse(amqpURL)
	require.NoError(t, err)
	u.Host = sp.ln.Addr().String()
	return u.String()
}

// When the confirm never arrives the publish must give up (the context deadline here; the
// built-in 5s bound otherwise) instead of blocking the outbox worker forever, and report an error.
func TestPublisher_ConfirmTimeoutFails(t *testing.T) {
	sp := newStallProxy(t)
	pub, err := rabbitmq.NewPublisher(sp.url(t))
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	sp.stall.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = pub.Publish(ctx, "", "k", "x")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 3*time.Second)
}

// A write that fails while the channel still looks open (here a header amqp091 cannot encode)
// is reported, and discards the channel so the next publish gets a fresh one. This is the
// deterministic counterpart of the write failure the stress tests only hit when a connection
// loss lands between the channel check and the write.
func TestPublisher_WriteFailureIsReportedAndChannelDiscarded(t *testing.T) {
	pub, err := rabbitmq.NewPublisher(amqpURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	before := rabbitmq.PublisherChannel(pub)
	err = rabbitmq.PublishWithHeaders(context.Background(), pub, "", "k", amqp.Table{"bad": make(chan int)})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to publish")

	require.NoError(t, pub.Publish(context.Background(), "", "k", "x"), "the next publish reopens the channel")
	assert.NotSame(t, before, rabbitmq.PublisherChannel(pub), "the failed write discarded the channel")
}
