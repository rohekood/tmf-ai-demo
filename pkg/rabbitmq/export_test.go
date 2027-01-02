package rabbitmq

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// Test-only access to internals so error paths can be driven deterministically.

// Dialer is the connection factory type used by RPCClient and the publisher.
type Dialer = func(url string) (*amqp.Connection, error)

// WithDialer replaces amqp.Dial in an RPCClient.
func WithDialer(d Dialer) RPCClientOption {
	return func(c *RPCClient) { c.dial = d }
}

// NewPublisherDial builds a Publisher with an injected dialer.
func NewPublisherDial(d Dialer, url string) (Publisher, error) { return newPublisher(d, url) }

// NewBareRPCClient returns a client that never connected.
func NewBareRPCClient() *RPCClient { return &RPCClient{done: make(chan struct{})} }

// Connect exposes RPCClient.connect.
func (c *RPCClient) Connect() error { return c.connect() }

// ConsumerChannel returns the channel used for replies and RPC publishes.
func (c *RPCClient) ConsumerChannel() *amqp.Channel {
	c.connMu.RLock()
	defer c.connMu.RUnlock()
	return c.consumerCh
}

// PoolAcquire takes a channel out of the fire-and-forget pool.
func (c *RPCClient) PoolAcquire(ctx context.Context) (*amqp.Channel, error) {
	return c.pool.acquire(ctx)
}

// PoolRelease puts a channel back into the fire-and-forget pool.
func (c *RPCClient) PoolRelease(ch *amqp.Channel) { c.pool.release(ch) }

// ChannelPool is the exported alias of channelPool.
type ChannelPool = channelPool

// NewChannelPool exposes newChannelPool.
func NewChannelPool(conn *amqp.Connection, size int) (*ChannelPool, error) {
	return newChannelPool(conn, size)
}

// Acquire exposes channelPool.acquire.
func (p *channelPool) Acquire(ctx context.Context) (*amqp.Channel, error) { return p.acquire(ctx) }

// Release exposes channelPool.release.
func (p *channelPool) Release(ch *amqp.Channel) { p.release(ch) }

// ConsumerConn returns the connection held by a Consumer built by this package.
func ConsumerConn(c Consumer) *amqp.Connection { return c.(*rabbitConsumer).conn }

// PendingCount returns the number of in-flight RPC calls awaiting a reply.
func (c *RPCClient) PendingCount() int {
	n := 0
	c.pending.Range(func(_, _ any) bool { n++; return true })
	return n
}

// PublisherConn returns the connection currently used by a Publisher built by this package.
func PublisherConn(p Publisher) *amqp.Connection { return p.(*rabbitPublisher).conn.Load() }

// PublisherChannel returns the channel currently used by a Publisher built by this package.
func PublisherChannel(p Publisher) *amqp.Channel {
	rp := p.(*rabbitPublisher)
	rp.mu.Lock()
	defer rp.mu.Unlock()
	if rp.ch == nil {
		return nil
	}
	return rp.ch.ch
}

// SetConfirmTimeout shortens the built-in confirm bound of a Publisher built by this package.
func SetConfirmTimeout(p Publisher, d time.Duration) { p.(*rabbitPublisher).confirmTimeout = d }

// WrapConfirmWaiter runs before ahead of every confirm wait of a Publisher built by this package,
// then calls through to the publisher's existing waiter, so a test can hold one publish's confirm
// open while others proceed and still exercise the real wait. The hook fires just before the real
// wait, not inside it, so "the publish is in its wait" holds only to within a few instructions;
// do not read it as a hard guarantee.
func WrapConfirmWaiter(p Publisher, before func(ctx context.Context)) {
	rp := p.(*rabbitPublisher)
	next := rp.waitConfirm
	rp.waitConfirm = func(ctx context.Context, dc *amqp.DeferredConfirmation) (bool, error) {
		before(ctx)
		return next(ctx, dc)
	}
}

// FillInflight occupies every in-flight slot and returns a func that frees them.
func FillInflight(p Publisher) (release func()) {
	rp := p.(*rabbitPublisher)
	for range cap(rp.inflight) {
		rp.inflight <- struct{}{}
	}
	return func() {
		for range cap(rp.inflight) {
			<-rp.inflight
		}
	}
}

// Install exposes Supervisor.install.
func (s *Supervisor) Install(conn *amqp.Connection) error { return s.install(conn) }

// Cancel cancels the Supervisor's context without waiting for anything.
func (s *Supervisor) Cancel() { s.cancel() }

// PublishWithHeaders publishes through the Publisher's confirmed path with caller-chosen
// headers, which the public API cannot set. A header value amqp091 cannot encode makes the
// write fail deterministically while the channel still looks open.
func PublishWithHeaders(ctx context.Context, p Publisher, exchange, key string, headers amqp.Table) error {
	return p.(*rabbitPublisher).publishConfirmed(ctx, exchange, key, false, amqp.Publishing{Headers: headers, Body: []byte("x")})
}

// SetConfirmWaiter replaces the confirm wait of a Publisher built by this package.
func SetConfirmWaiter(p Publisher, w func(ctx context.Context, dc *amqp.DeferredConfirmation) (bool, error)) {
	p.(*rabbitPublisher).waitConfirm = w
}

// PublisherPending returns how many mandatory publishes the current channel still tracks as
// awaiting an outcome, and how many unclaimed returns it holds.
func PublisherPending(p Publisher) (pending, got int) {
	rp := p.(*rabbitPublisher)
	rp.mu.Lock()
	pc := rp.ch
	rp.mu.Unlock()
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return len(pc.pending), len(pc.got)
}

// FailQos makes the Consumer's prefetch call fail with err.
func FailQos(c Consumer, err error) { c.(*rabbitConsumer).qos = func(int) error { return err } }

// PrefetchFromEnvForTest exposes prefetchFromEnv.
func PrefetchFromEnvForTest() int { return prefetchFromEnv() }

// PrefetchOf returns the prefetch a consumer configured with opts would use.
func PrefetchOf(_ testing.TB, opts ...ConsumerOption) int {
	c := &rabbitConsumer{prefetch: prefetchFromEnv()}
	for _, o := range opts {
		o(c)
	}
	return c.prefetch
}

// SignalClose does the first half of Consumer.Close (marks it closing) and leaves the channel
// open, reproducing the window in which Close has started but the broker has not yet closed the
// channel, so deliveries the client already buffered are still handed to the dispatch loop.
func SignalClose(c Consumer) { rc := c.(*rabbitConsumer); rc.markClosing() }

// FailQosOnce makes the Consumer's next prefetch call fail with err; later calls reach the broker.
func FailQosOnce(c Consumer, err error) {
	rc := c.(*rabbitConsumer)
	real := rc.qos
	rc.qos = func(n int) error {
		rc.qos = real
		return err
	}
}

// FailConsumeOnce makes the Consumer's next basic.consume fail with err; later calls reach the broker.
func FailConsumeOnce(c Consumer, err error) {
	rc := c.(*rabbitConsumer)
	real := rc.consume
	rc.consume = func() (<-chan amqp.Delivery, error) {
		rc.consume = real
		return nil, err
	}
}

// HandlerCount returns how many handlers the Consumer has registered.
func HandlerCount(c Consumer) int {
	rc := c.(*rabbitConsumer)
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return len(rc.handlers)
}

// TrackedConsumerConns reports how many connections the consumer registry still holds.
func TrackedConsumerConns() int {
	consumerRegistry.mu.Lock()
	defer consumerRegistry.mu.Unlock()
	return len(consumerRegistry.byConn)
}

// testWatchers counts live connection watcher goroutines through the watcherLifecycle seam.
// A counter polled by AwaitConsumerWatchers (not a sync.WaitGroup) so a timed-out wait leaves
// no goroutine blocked in Wait behind it.
var testWatchers atomic.Int64

func init() {
	watcherLifecycle = func(started bool) {
		if started {
			testWatchers.Add(1)
		} else {
			testWatchers.Add(-1)
		}
	}
}

// AwaitConsumerWatchers waits until every connection watcher goroutine has exited, or the
// timeout passes, and reports whether they all did. It polls, so a timeout leaves nothing running. Tests that arm watchers (consumers on a
// connection) call it after closing the connection so no goroutine outlives its test.
func AwaitConsumerWatchers(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for testWatchers.Load() > 0 {
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
	return true
}
