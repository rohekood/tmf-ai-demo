package rabbitmq_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
)

// collector (see countBodies) consumes a queue in the background and counts the bodies it sees.
type collector struct {
	mu   sync.Mutex
	seen map[string]int
}

func countBodies(t *testing.T, ch *amqp.Channel, q string) *collector {
	t.Helper()
	msgs, err := ch.Consume(q, "", true, false, false, false, nil)
	require.NoError(t, err)
	c := &collector{seen: map[string]int{}}
	go func() {
		for d := range msgs {
			c.mu.Lock()
			c.seen[string(d.Body)]++
			c.mu.Unlock()
		}
	}()
	return c
}

func (c *collector) count(body string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.seen[body]
}

func (c *collector) total() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, v := range c.seen {
		n += v
	}
	return n
}

// runAll runs f on n goroutines and fails the test if they do not all finish: a publish that
// hangs instead of failing is exactly what these tests exist to catch.
func runAll(t *testing.T, n int, f func(i int)) {
	t.Helper()
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() { defer wg.Done(); f(i) }()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("publishes did not finish: a publish is hanging")
	}
}

// Many concurrent publishes through one Publisher (more than the in-flight bound): every call
// gets its own ack, and every message arrives exactly once.
func TestPublisher_ConcurrentPublishesAreAllConfirmed(t *testing.T) {
	pub, err := rabbitmq.NewPublisher(amqpURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	ex, q := uniq("ex.conc"), uniq("q.conc")
	_, ch := rawChannel(t)
	declareBoundQueue(t, ch, ex, q, "k")
	got := countBodies(t, ch, q)

	const workers, each = 100, 20
	var failures atomic.Int32
	runAll(t, workers, func(w int) {
		for j := range each {
			if err := pub.Publish(context.Background(), ex, "k", fmt.Sprintf("m-%d-%d", w, j)); err != nil {
				failures.Add(1)
			}
		}
	})
	require.Zero(t, failures.Load(), "every publish must be acked")

	require.Eventually(t, func() bool { return got.total() == workers*each }, waitFor, 10*time.Millisecond)
	for w := range workers {
		for j := range each {
			require.Equal(t, 1, got.count(fmt.Sprintf(`"m-%d-%d"`, w, j)), "message m-%d-%d", w, j)
		}
	}
}

// Mandatory publishes in flight together: a return is attributed to the publish it belongs to,
// never to a neighbour, and a nack never turns into success.
func TestPublisher_ConcurrentMandatoryReturnsAreAttributedPerPublish(t *testing.T) {
	pub, err := rabbitmq.NewPublisher(amqpURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	ex, q := uniq("ex.mand"), uniq("q.mand")
	_, ch := rawChannel(t)
	declareBoundQueue(t, ch, ex, q, "bound")
	got := countBodies(t, ch, q)

	const workers, each = 40, 25
	var wrong atomic.Int32
	var delivered atomic.Int32
	ctx := rabbitmq.WithMandatory(context.Background())
	runAll(t, workers, func(w int) {
		for j := range each {
			unroutable := (w+j)%2 == 1
			key := "bound"
			if unroutable {
				key = "unbound"
			}
			err := pub.Publish(ctx, ex, key, fmt.Sprintf("m-%d-%d", w, j))
			switch {
			case unroutable && errors.Is(err, rabbitmq.ErrUnroutable):
			case !unroutable && err == nil:
				delivered.Add(1)
			default:
				wrong.Add(1)
			}
		}
	})
	assert.Zero(t, wrong.Load(), "every unroutable publish fails with ErrUnroutable and every routable one succeeds")
	require.Eventually(t, func() bool { return got.total() == int(delivered.Load()) }, waitFor, 10*time.Millisecond)
	for w := range workers {
		for j := range each {
			want := 0
			if (w+j)%2 == 0 {
				want = 1
			}
			require.Equal(t, want, got.count(fmt.Sprintf(`"m-%d-%d"`, w, j)))
		}
	}
}

// Publishes racing the channel being closed by the broker and the connection being lost: no call
// hangs, every call that reports success is on the queue, and the publisher still works after.
func TestPublisher_PublishDuringReopenAndRedialStress(t *testing.T) {
	pub, err := rabbitmq.NewPublisher(amqpURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	ex, q := uniq("ex.stress"), uniq("q.stress")
	_, ch := rawChannel(t)
	declareBoundQueue(t, ch, ex, q, "k")
	got := countBodies(t, ch, q)

	var stop atomic.Bool
	var mu sync.Mutex
	var acked []string
	var disruptor sync.WaitGroup
	disruptor.Add(1)
	go func() {
		defer disruptor.Done()
		for i := 0; !stop.Load(); i++ {
			if i%3 == 2 {
				_ = rabbitmq.PublisherConn(pub).Close() // connection lost: redial
			} else {
				_ = pub.Publish(context.Background(), uniq("ex.missing"), "k", "x") // broker closes the channel: reopen
			}
			time.Sleep(15 * time.Millisecond)
		}
	}()

	runAll(t, 8, func(w int) {
		for j := 0; j < 150; j++ {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			body := fmt.Sprintf("m-%d-%d", w, j)
			if err := pub.Publish(ctx, ex, "k", body); err == nil {
				mu.Lock()
				acked = append(acked, body)
				mu.Unlock()
			}
			cancel()
		}
	})
	stop.Store(true)
	disruptor.Wait()

	require.NotEmpty(t, acked, "some publishes must get through between the disruptions")
	require.NoError(t, pub.Publish(context.Background(), ex, "k", "final"), "the publisher recovers")
	require.Eventually(t, func() bool {
		for _, b := range acked {
			if got.count(fmt.Sprintf("%q", b)) == 0 {
				return false
			}
		}
		return got.count(`"final"`) == 1
	}, waitFor, 10*time.Millisecond, "an acked message was lost")
}

// Close while publishes are in flight and the publisher is redialling: every publish returns
// (none hangs, none succeeds after Close returned) and the publisher stays closed.
func TestPublisher_CloseDuringRedialStress(t *testing.T) {
	var slow atomic.Bool
	dial := func(u string) (*amqp.Connection, error) {
		if slow.Load() {
			time.Sleep(30 * time.Millisecond) // widen the redial window Close races with
		}
		return amqp.Dial(u)
	}
	pub, err := rabbitmq.NewPublisherDial(dial, amqpURL)
	require.NoError(t, err)

	ex, q := uniq("ex.closestress"), uniq("q.closestress")
	_, ch := rawChannel(t)
	declareBoundQueue(t, ch, ex, q, "k")

	slow.Store(true)
	var closed atomic.Bool
	var lateSuccess atomic.Int32
	go func() {
		time.Sleep(300 * time.Millisecond)
		for range 5 {
			_ = rabbitmq.PublisherConn(pub).Close()
			time.Sleep(20 * time.Millisecond)
		}
		_ = pub.Close()
		closed.Store(true)
	}()

	runAll(t, 8, func(w int) {
		for j := 0; j < 400; j++ {
			wasClosed := closed.Load()
			err := pub.Publish(context.Background(), ex, "k", fmt.Sprintf("m-%d-%d", w, j))
			if wasClosed && err == nil {
				lateSuccess.Add(1)
			}
			if wasClosed {
				return
			}
		}
	})
	assert.Zero(t, lateSuccess.Load(), "no publish may succeed after Close returned")
	require.Eventually(t, closed.Load, waitFor, 10*time.Millisecond)
	require.ErrorIs(t, pub.Publish(context.Background(), ex, "k", "x"), amqp.ErrClosed)
}

// With every in-flight slot taken a publish waits for one, and gives up with the caller's context.
func TestPublisher_PublishWaitingForAnInflightSlotHonoursContext(t *testing.T) {
	pub, err := rabbitmq.NewPublisher(amqpURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	release := rabbitmq.FillInflight(pub)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, pub.Publish(ctx, "", "k", "x"), context.DeadlineExceeded)

	release()
	require.NoError(t, pub.Publish(context.Background(), "", "k", "x"))
}

// The built-in confirm bound (no earlier caller deadline) fails the publish and discards the
// channel, whose state is unknown.
func TestPublisher_BuiltInConfirmTimeoutDiscardsChannel(t *testing.T) {
	sp := newStallProxy(t)
	pub, err := rabbitmq.NewPublisher(sp.url(t))
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	rabbitmq.SetConfirmTimeout(pub, 200*time.Millisecond)

	sp.stall.Store(true)
	err = pub.Publish(context.Background(), "", "k", "x")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Contains(t, err.Error(), "no publisher confirm")
	assert.Nil(t, rabbitmq.PublisherChannel(pub), "the channel is dropped so the next publish reopens it")
}

// A caller's own deadline says nothing about the channel: it must stay, because discarding it
// would fail every other publish pipelined on it.
func TestPublisher_CallerDeadlineKeepsChannel(t *testing.T) {
	sp := newStallProxy(t)
	pub, err := rabbitmq.NewPublisher(sp.url(t))
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	before := rabbitmq.PublisherChannel(pub)
	sp.stall.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, pub.Publish(ctx, "", "k", "x"), context.DeadlineExceeded)
	assert.Same(t, before, rabbitmq.PublisherChannel(pub))
}

// A confirm still pending when the channel dies (here the connection is dropped under a stalled
// broker) resolves as a failure at once: it neither hangs nor reports success.
func TestPublisher_InflightConfirmFailsWhenChannelCloses(t *testing.T) {
	sp := newStallProxy(t)
	pub, err := rabbitmq.NewPublisher(sp.url(t))
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	sp.stall.Store(true)
	result := make(chan error, 1)
	go func() { result <- pub.Publish(rabbitmq.WithMandatory(context.Background()), uniq("ex.any"), "k", "x") }()
	time.Sleep(300 * time.Millisecond) // the publish is written and awaiting its confirm
	_ = rabbitmq.PublisherConn(pub).CloseDeadline(time.Now().Add(200 * time.Millisecond))

	select {
	case err := <-result:
		require.ErrorIs(t, err, rabbitmq.ErrNacked)
	case <-time.After(3 * time.Second):
		t.Fatal("the in-flight publish hung after its channel closed")
	}
}

// Sequential versus concurrent throughput through one Publisher (confirms on). The concurrent
// run overlaps broker round trips, so it should scale with parallelism rather than 1/RTT.
func BenchmarkPublisher_Publish(b *testing.B) {
	pub, err := rabbitmq.NewPublisher(amqpURL)
	require.NoError(b, err)
	defer func() { _ = pub.Close() }()

	conn, err := amqp.Dial(amqpURL)
	require.NoError(b, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(b, err)
	ex, q := uniq("ex.bench"), uniq("q.bench")
	require.NoError(b, ch.ExchangeDeclare(ex, "topic", false, true, false, false, nil))
	_, err = ch.QueueDeclare(q, false, true, false, false, nil)
	require.NoError(b, err)
	require.NoError(b, ch.QueueBind(q, "k", ex, false, nil))

	b.Run("sequential", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if err := pub.Publish(context.Background(), ex, "k", i); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("concurrent", func(b *testing.B) {
		b.SetParallelism(8)
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if err := pub.Publish(context.Background(), ex, "k", 1); err != nil {
					b.Error(err)
					return
				}
			}
		})
	})
}

// Publishes overlap: while publish A's confirm wait is held open (it has already written its
// message), publish B must complete its write and its confirm and return. If the confirm wait
// were serialised (held under a lock shared by publishes), B could not finish until A is
// released. The hold is a channel, so nothing here depends on timing.
func TestPublisher_PublishesOverlapWhileAnotherConfirmIsHeld(t *testing.T) {
	pub, err := rabbitmq.NewPublisher(amqpURL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = pub.Close() }) // runs after the release cleanup below (LIFO)

	ex, q := uniq("ex.overlap"), uniq("q.overlap")
	_, ch := rawChannel(t)
	declareBoundQueue(t, ch, ex, q, "k")

	var calls atomic.Int32
	held := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseA := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseA) // every failure path frees A
	rabbitmq.WrapConfirmWaiter(pub, func(context.Context) {
		if calls.Add(1) == 1 { // publish A
			close(held)
			<-release
		}
	})

	aDone := make(chan error, 1)
	go func() { aDone <- pub.Publish(context.Background(), ex, "k", "a") }()
	select {
	case <-held:
	case <-time.After(30 * time.Second):
		t.Fatal("publish A never reached its confirm wait")
	}

	bDone := make(chan error, 1)
	go func() { bDone <- pub.Publish(context.Background(), ex, "k", "b") }()
	select {
	case err := <-bDone:
		require.NoError(t, err, "B must be confirmed while A's confirm is held")
	case <-time.After(10 * time.Second):
		t.Fatal("publish B did not complete while publish A's confirm was held: publishes are serialised")
	}

	select {
	case err := <-aDone:
		t.Fatalf("A returned while its confirm was held: %v", err)
	default:
	}
	releaseA()
	require.NoError(t, <-aDone)
}

// Same property, through the real confirm wait: with the broker's confirms frozen, publish A sits
// in the default waiter (its long built-in bound is never reached), and publish B (short
// deadline) must give up on its own deadline while A is still waiting. A lock held across the
// default waiter would keep B queued behind A, so A would return first. Nothing here races a
// wall clock: A is known to be in its wait by a signal, and it is released by closing the
// publisher in cleanup.
func TestPublisher_DefaultWaiterDoesNotSerialisePublishes(t *testing.T) {
	sp := newStallProxy(t)
	pub, err := rabbitmq.NewPublisher(sp.url(t))
	require.NoError(t, err)
	rabbitmq.SetConfirmTimeout(pub, 30*time.Second)

	var calls atomic.Int32
	entered := make(chan struct{})
	rabbitmq.WrapConfirmWaiter(pub, func(context.Context) {
		if calls.Add(1) == 1 { // publish A: its frame is written, the real wait follows
			close(entered)
		}
	})

	sp.stall.Store(true)
	aDone := make(chan error, 1)
	go func() { aDone <- pub.Publish(context.Background(), "", "k", "a") }()
	t.Cleanup(func() { // runs first: closing the publisher frees A, then wait for it
		_ = pub.Close()
		select {
		case err := <-aDone:
			_ = err // A's result is irrelevant here
		case <-time.After(30 * time.Second):
		}
	})
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("publish A never reached its confirm wait")
	}

	// The stall proxy drops every server-to-client byte, heartbeats included, so the client
	// connection dies once heartbeats stop arriving, which cannot happen sooner than one
	// negotiated heartbeat interval after the stall begins (in practice ~1.5x, about 15s for the
	// 10s default). The margin below is therefore derived from the live connection rather than
	// from a measured number: if the heartbeat shrinks, this fails loudly instead of the
	// timing bound silently losing its margin.
	const bDeadline, bBound = 2 * time.Second, 6 * time.Second
	hb := rabbitmq.PublisherConn(pub).Config.Heartbeat
	require.Greater(t, hb, bBound+2*time.Second, "the negotiated heartbeat must leave a margin between B's bound and connection death")

	ctx, cancel := context.WithTimeout(context.Background(), bDeadline)
	defer cancel()
	start := time.Now()
	bErr := pub.Publish(ctx, "", "k", "b")
	elapsed := time.Since(start)
	// The timing assertion carries the mutation power. A correct B returns at ~2s, while a
	// serialised B (p.mu or a global mutex held across the wait, or send() waiting on the
	// previous confirm) cannot return before connection death (>= hb, about 15s), when A is
	// nacked. The 6s bound sits between the two.
	t.Logf("publish B returned after %v", elapsed)
	assert.Less(t, elapsed, bBound, "B must give up on its own 2s deadline, not wait behind A (released only by connection death, >= one heartbeat)")
	require.ErrorIs(t, bErr, context.DeadlineExceeded)
	// A is still inside its wait when B returns (B returned inside 6s, before connection death at
	// ~15s and A's 30s bound), so a returned A means the publishes were coupled.
	select {
	case err := <-aDone:
		t.Fatalf("A returned (%v) before B gave up: B was queued behind A's confirm wait", err)
	default:
	}
}

// A mandatory publish that ends without a confirm must be forgotten by the channel's return
// bookkeeping (abandon calls pubChannel.finish): otherwise its MessageId stays pending forever,
// and the broker's late basic.return for it would be stored in "got" and never claimed, a leak
// that grows with every confirm timeout. The caller's own context ends the publish here, so the
// channel is kept and the bookkeeping is observable on it.
func TestPublisher_AbandonedMandatoryPublishIsForgotten(t *testing.T) {
	pub, err := rabbitmq.NewPublisher(amqpURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	ctx, cancel := context.WithCancel(rabbitmq.WithMandatory(context.Background()))
	defer cancel()
	rabbitmq.SetConfirmWaiter(pub, func(context.Context, *amqp.DeferredConfirmation) (bool, error) {
		pending, _ := rabbitmq.PublisherPending(pub)
		assert.Equal(t, 1, pending, "the mandatory publish is tracked while it awaits its confirm")
		cancel()
		return false, context.Canceled
	})
	before := rabbitmq.PublisherChannel(pub)

	err = pub.Publish(ctx, uniq("ex.any"), "k", "x")

	require.ErrorIs(t, err, context.Canceled)
	assert.Contains(t, err.Error(), "no publisher confirm")
	assert.Same(t, before, rabbitmq.PublisherChannel(pub), "a caller cancellation keeps the channel")
	pending, got := rabbitmq.PublisherPending(pub)
	assert.Zero(t, pending, "the abandoned publish's MessageId is no longer pending")
	assert.Zero(t, got)
}
