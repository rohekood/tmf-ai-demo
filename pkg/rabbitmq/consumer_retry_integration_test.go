package rabbitmq_test

import (
	"context"
	"encoding/json"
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

const testBackoff = 40 * time.Millisecond

// callLog records handler invocation times.
type callLog struct {
	mu    sync.Mutex
	times []time.Time
}

func (l *callLog) add() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.times = append(l.times, time.Now())
	return len(l.times)
}

func (l *callLog) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.times)
}

func (l *callLog) gaps() []time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	var g []time.Duration
	for i := 1; i < len(l.times); i++ {
		g = append(g, l.times[i].Sub(l.times[i-1]))
	}
	return g
}

// awaitDLQ polls the queue's DLQ until a message arrives.
func awaitDLQ(t *testing.T, ch *amqp.Channel, q string) amqp.Delivery {
	t.Helper()
	var d amqp.Delivery
	require.Eventually(t, func() bool {
		var ok bool
		var err error
		d, ok, err = ch.Get(q+rabbitmq.DeadLetterQueueSuffix, true)
		return err == nil && ok
	}, waitFor, 20*time.Millisecond, "message never reached the DLQ")
	return d
}

func assertDLQEmpty(t *testing.T, ch *amqp.Channel, q string) {
	t.Helper()
	assert.Equal(t, 0, readyMessages(t, ch, q+rabbitmq.DeadLetterQueueSuffix))
}

func TestConsumer_SuccessAcksAndLeavesDLQEmpty(t *testing.T) {
	got := make(chan delivered, 1)
	c, ex, q := startConsumer(t, "evt.ok", collect(got), rabbitmq.WithRetryBackoff(testBackoff))
	_, ch := rawChannel(t)

	publishRaw(t, ch, ex, "evt.ok", amqp.Publishing{Body: []byte(`1`)})
	next(t, got)

	require.NoError(t, c.Close()) // waits for the running handler's ack; anything unacked would be requeued
	assert.Equal(t, 0, readyMessages(t, ch, q))
	assertDLQEmpty(t, ch, q)
}

func TestConsumer_TransientErrorIsRetriedThenSucceeds(t *testing.T) {
	var calls callLog
	c, ex, q := startConsumer(t, "evt.flaky", func(context.Context, []byte) error {
		if calls.add() < 3 {
			return assert.AnError
		}
		return nil
	}, rabbitmq.WithRetryBackoff(testBackoff))
	_, ch := rawChannel(t)

	publishRaw(t, ch, ex, "evt.flaky", amqp.Publishing{Body: []byte(`1`)})
	require.Eventually(t, func() bool { return calls.count() == 3 }, waitFor, 10*time.Millisecond)

	// Absence check (no further attempts), so a fixed settle window is the only option.
	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, 3, calls.count(), "no further attempts after success")
	require.NoError(t, c.Close())
	assert.Equal(t, 0, readyMessages(t, ch, q))
	assertDLQEmpty(t, ch, q)
}

func TestConsumer_TransientErrorIsDeadLetteredAfterThreeRetriesWithBackoff(t *testing.T) {
	var calls callLog
	_, ex, q := startConsumer(t, "evt.down", func(context.Context, []byte) error {
		calls.add()
		return assert.AnError
	}, rabbitmq.WithRetryBackoff(testBackoff))
	_, ch := rawChannel(t)

	publishRaw(t, ch, ex, "evt.down", amqp.Publishing{Body: []byte(`payload`), CorrelationId: "c-1"})

	dead := awaitDLQ(t, ch, q)
	assert.Equal(t, `payload`, string(dead.Body))
	assert.Equal(t, "c-1", dead.CorrelationId)
	assert.Equal(t, 4, calls.count(), "1 delivery + 3 retries")

	gaps := calls.gaps()
	require.Len(t, gaps, 3)
	assert.GreaterOrEqual(t, gaps[0], testBackoff)
	assert.GreaterOrEqual(t, gaps[1], 2*testBackoff)
	assert.GreaterOrEqual(t, gaps[2], 4*testBackoff)

	// Absence check (no redelivery after dead-lettering): a fixed settle window.
	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, 4, calls.count(), "dead-lettered messages are not redelivered")
	assert.Equal(t, 0, readyMessages(t, ch, q))
}

func TestConsumer_PermanentErrorGoesStraightToDLQ(t *testing.T) {
	cases := map[string]error{
		"marked permanent": rabbitmq.Permanent(assert.AnError),
		"json syntax":      json.Unmarshal([]byte(`{`), &struct{}{}),
		"json type":        json.Unmarshal([]byte(`{"a":"x"}`), &struct{ A int }{}),
		"wrapped":          fmt.Errorf("decode: %w", rabbitmq.Permanent(assert.AnError)),
	}
	for name, failure := range cases {
		t.Run(name, func(t *testing.T) {
			var calls callLog
			_, ex, q := startConsumer(t, "evt.bad", func(context.Context, []byte) error {
				calls.add()
				return failure
			}, rabbitmq.WithRetryBackoff(testBackoff))
			_, ch := rawChannel(t)

			publishRaw(t, ch, ex, "evt.bad", amqp.Publishing{Body: []byte(`bad`)})

			assert.Equal(t, `bad`, string(awaitDLQ(t, ch, q).Body))
			// Absence check (no retry of a permanent error): a fixed settle window.
			time.Sleep(200 * time.Millisecond)
			assert.Equal(t, 1, calls.count(), "a permanent error is never retried")
		})
	}
}

func TestConsumer_MaxRetriesZeroDeadLettersOnFirstFailure(t *testing.T) {
	var calls callLog
	_, ex, q := startConsumer(t, "evt.once", func(context.Context, []byte) error {
		calls.add()
		return assert.AnError
	}, rabbitmq.WithMaxRetries(0))
	_, ch := rawChannel(t)

	publishRaw(t, ch, ex, "evt.once", amqp.Publishing{Body: []byte(`1`)})
	awaitDLQ(t, ch, q)
	assert.Equal(t, 1, calls.count())
}

func TestConsumer_CloseDuringBackoffRequeuesInsteadOfDeadLettering(t *testing.T) {
	var calls callLog
	c, ex, q := startConsumer(t, "evt.slow", func(context.Context, []byte) error {
		calls.add()
		return assert.AnError
	}, rabbitmq.WithRetryBackoff(time.Hour))
	_, ch := rawChannel(t)

	publishRaw(t, ch, ex, "evt.slow", amqp.Publishing{Body: []byte(`1`)})
	require.Eventually(t, func() bool { return calls.count() == 1 }, waitFor, 10*time.Millisecond)

	start := time.Now()
	require.NoError(t, c.Close())
	assert.Less(t, time.Since(start), 2*time.Second, "Close aborts the backoff instead of waiting out the grace")
	require.Eventually(t, func() bool { return readyMessages(t, ch, q) == 1 }, waitFor, 20*time.Millisecond,
		"an in-flight retry must be redelivered after shutdown, not lost")
	assertDLQEmpty(t, ch, q)
	assert.Equal(t, 1, calls.count())
}

func TestConsumer_EachAttemptGetsAFreshContext(t *testing.T) {
	var seen atomic.Int32
	var mu sync.Mutex
	var ctxs []context.Context
	_, ex, q := startConsumer(t, "evt.ctx", func(ctx context.Context, _ []byte) error {
		mu.Lock()
		ctxs = append(ctxs, ctx)
		mu.Unlock()
		if seen.Add(1) == 1 {
			return assert.AnError
		}
		return nil
	}, rabbitmq.WithRetryBackoff(testBackoff), rabbitmq.WithMessageTimeout(time.Minute))
	_, ch := rawChannel(t)

	publishRaw(t, ch, ex, "evt.ctx", amqp.Publishing{Body: []byte(`1`), CorrelationId: "corr-r"})
	require.Eventually(t, func() bool { return seen.Load() == 2 }, waitFor, 10*time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, ctxs, 2)
	assert.Error(t, ctxs[0].Err(), "the first attempt's context is released before the retry")
	assert.Equal(t, "corr-r", ctxs[1].Value(rabbitmq.ContextKeyCorrelationID))
	assertDLQEmpty(t, ch, q)
}

func TestConsumer_DeclaresQueueWithDeadLetterTopology(t *testing.T) {
	_, _, q := startConsumer(t, "evt.topo", collect(make(chan delivered, 1)))
	_, ch := rawChannel(t)

	// Idempotent redeclare only succeeds with exactly the arguments the consumer used.
	_, err := ch.QueueDeclare(q, true, false, false, false, amqp.Table{"x-dead-letter-exchange": q + ".dlx"})
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclarePassive(q+".dlx", "fanout", true, false, false, false, nil))
	_, err = ch.QueueDeclarePassive(q+".dlq", true, false, false, false, nil)
	require.NoError(t, err)
}

func TestConsumer_CustomDeadLetterExchangeIsShared(t *testing.T) {
	dlx := uniq("tmf.shared.dlx")
	_, ex, q := startConsumer(t, "evt.shared", func(context.Context, []byte) error {
		return rabbitmq.Permanent(errors.New("nope"))
	}, rabbitmq.WithDeadLetterExchange(dlx))
	_, ch := rawChannel(t)

	require.NoError(t, ch.ExchangeDeclarePassive(dlx, "fanout", true, false, false, false, nil))
	publishRaw(t, ch, ex, "evt.shared", amqp.Publishing{Body: []byte(`1`)})
	awaitDLQ(t, ch, q)
}

func TestNewConsumer_DeadLetterDeclareErrors(t *testing.T) {
	t.Run("DLX exists with a different type", func(t *testing.T) {
		_, ch := rawChannel(t)
		q := uniq("q.dlxclash")
		require.NoError(t, ch.ExchangeDeclare(q+".dlx", "direct", true, false, false, false, nil))

		c, err := rabbitmq.NewConsumer(amqpURL, uniq("ex"), q)
		require.Error(t, err)
		assert.Nil(t, c)
		assert.Contains(t, err.Error(), "dead-letter topology")
	})

	t.Run("queue already exists without the DLX arguments (PRECONDITION_FAILED)", func(t *testing.T) {
		_, ch := rawChannel(t)
		ex, q := uniq("ex.legacy"), uniq("q.legacy")
		declareBoundQueue(t, ch, ex, q, "evt.legacy")

		c, err := rabbitmq.NewConsumer(amqpURL, ex, q)
		require.Error(t, err)
		assert.Nil(t, c)
		assert.Contains(t, err.Error(), "PRECONDITION_FAILED")
	})

	t.Run("passive declare accepts a queue without arguments and creates no DLQ", func(t *testing.T) {
		t.Setenv("RABBITMQ_PASSIVE_DECLARE", "true")
		_, ch := rawChannel(t)
		ex, q := uniq("ex.legacy2"), uniq("q.legacy2")
		declareBoundQueue(t, ch, ex, q, "evt.legacy")

		c, err := rabbitmq.NewConsumer(amqpURL, ex, q)
		require.NoError(t, err)
		require.NoError(t, c.Close())

		_, err = ch.QueueDeclarePassive(q+".dlq", true, false, false, false, nil)
		assert.Error(t, err)
	})
}

func TestPermanentErrors(t *testing.T) {
	assert.NoError(t, rabbitmq.Permanent(nil))

	err := rabbitmq.Permanent(assert.AnError)
	assert.ErrorIs(t, err, rabbitmq.ErrPermanent)
	assert.ErrorIs(t, err, assert.AnError)
	assert.Equal(t, assert.AnError.Error(), err.Error())

	assert.True(t, rabbitmq.IsPermanent(err))
	assert.True(t, rabbitmq.IsPermanent(json.Unmarshal([]byte(`{`), &struct{}{})))
	assert.False(t, rabbitmq.IsPermanent(assert.AnError))
	assert.False(t, rabbitmq.IsPermanent(nil))
}

func TestConsumer_CloseDoesNotRunHandlersForBufferedDeliveries(t *testing.T) {
	var calls callLog
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	c, ex, q := startConsumer(t, "evt.buf", func(context.Context, []byte) error {
		if calls.add() == 1 {
			entered <- struct{}{}
			<-release
		}
		return nil
	}, rabbitmq.WithPrefetch(0))
	_, ch := rawChannel(t)

	for i := range 3 {
		publishRaw(t, ch, ex, "evt.buf", amqp.Publishing{Body: []byte{byte('a' + i)}})
	}
	<-entered
	// Every message has been pushed to the client (1 in the handler, 2 buffered).
	require.Eventually(t, func() bool {
		info, err := ch.QueueDeclarePassive(q, true, false, false, false, nil)
		return err == nil && info.Messages == 0
	}, waitFor, 10*time.Millisecond)

	// Close is in progress (marked closing) but the channel is still open: the window in which
	// buffered deliveries used to keep being handled.
	rabbitmq.SignalClose(c)
	close(release)

	// The handler that was already running finishes; the buffered two must not start.
	// Absence check, so a fixed settle window is the only option.
	time.Sleep(300 * time.Millisecond)
	assert.Equal(t, 1, calls.count(), "buffered deliveries must not be handled after Close")
	require.NoError(t, c.Close())
	require.Eventually(t, func() bool { return readyMessages(t, ch, q) == 2 }, waitFor, 20*time.Millisecond,
		"the unhandled buffered deliveries are requeued, not lost")
}

func TestConsumer_PrefetchBoundsUnackedDeliveries(t *testing.T) {
	var calls callLog
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	_, ex, q := startConsumer(t, "evt.qos", func(context.Context, []byte) error {
		if calls.add() == 1 {
			entered <- struct{}{}
			<-release
		}
		return nil
	}, rabbitmq.WithPrefetch(2))
	t.Cleanup(func() { close(release) })
	_, ch := rawChannel(t)

	for range 5 {
		publishRaw(t, ch, ex, "evt.qos", amqp.Publishing{Body: []byte(`1`)})
	}
	<-entered
	// The consumer holds at most 2 unacked (1 in the handler, 1 buffered): 3 stay ready.
	require.Eventually(t, func() bool { return readyMessages(t, ch, q) == 3 }, waitFor, 10*time.Millisecond)
	// Absence check (it must not grow beyond the bound): a fixed settle window.
	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, 3, readyMessages(t, ch, q))
}

func TestConsumer_DefaultPrefetchIsBounded(t *testing.T) {
	t.Setenv(rabbitmq.PrefetchEnv, "")
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var calls callLog
	_, ex, q := startConsumer(t, "evt.dq", func(context.Context, []byte) error {
		if calls.add() == 1 {
			entered <- struct{}{}
			<-release
		}
		return nil
	})
	t.Cleanup(func() { close(release) })
	_, ch := rawChannel(t)

	total := rabbitmq.DefaultPrefetch + 5
	for range total {
		publishRaw(t, ch, ex, "evt.dq", amqp.Publishing{Body: []byte(`1`)})
	}
	<-entered
	require.Eventually(t, func() bool { return readyMessages(t, ch, q) == 5 }, waitFor, 10*time.Millisecond)
}

func TestConsumer_PrefetchEnvOverridesDefault(t *testing.T) {
	t.Setenv(rabbitmq.PrefetchEnv, "1")
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var calls callLog
	_, ex, q := startConsumer(t, "evt.env", func(context.Context, []byte) error {
		if calls.add() == 1 {
			entered <- struct{}{}
			<-release
		}
		return nil
	})
	t.Cleanup(func() { close(release) })
	_, ch := rawChannel(t)

	for range 3 {
		publishRaw(t, ch, ex, "evt.env", amqp.Publishing{Body: []byte(`1`)})
	}
	<-entered
	require.Eventually(t, func() bool { return readyMessages(t, ch, q) == 2 }, waitFor, 10*time.Millisecond)
}

func TestConsumer_InvalidPrefetchFallsBack(t *testing.T) {
	for _, v := range []string{"abc", "-3"} {
		t.Setenv(rabbitmq.PrefetchEnv, v)
		assert.Equal(t, rabbitmq.DefaultPrefetch, rabbitmq.PrefetchFromEnvForTest(), v)
	}
	assert.Equal(t, 7, rabbitmq.PrefetchOf(t, rabbitmq.WithPrefetch(7)))
	assert.Equal(t, rabbitmq.DefaultPrefetch, rabbitmq.PrefetchOf(t, rabbitmq.WithPrefetch(-1)), "negative is ignored")
}

func TestConsumer_SubscribeReportsPrefetchFailure(t *testing.T) {
	c, err := rabbitmq.NewConsumer(amqpURL, uniq("ex.qosfail"), uniq("q.qosfail"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	rabbitmq.FailQos(c, assert.AnError)

	err = c.Subscribe("evt.a", collect(make(chan delivered, 1)))
	require.ErrorIs(t, err, assert.AnError)
	assert.Contains(t, err.Error(), "failed to set prefetch")
}

// A failed first Subscribe must leave the consumer able to start on the next one.
func TestConsumer_SubscribeRecoversAfterStartFailure(t *testing.T) {
	cases := map[string]func(rabbitmq.Consumer, error){
		"qos":     rabbitmq.FailQosOnce,
		"consume": rabbitmq.FailConsumeOnce,
	}
	for name, inject := range cases {
		t.Run(name, func(t *testing.T) {
			ex, q := uniq("ex.recover"), uniq("q.recover")
			c, err := rabbitmq.NewConsumer(amqpURL, ex, q)
			require.NoError(t, err)
			t.Cleanup(func() { _ = c.Close() })
			inject(c, assert.AnError)

			// The failed Subscribe's handler is distinct from the retried one so a handler leaked
			// by the failed start cannot hide behind the retried one.
			var leaked atomic.Int32
			failedHandler := func(context.Context, []byte) error { leaked.Add(1); return nil }
			got := make(chan delivered, 1)
			require.ErrorIs(t, c.Subscribe("evt.a", failedHandler), assert.AnError)
			assert.Zero(t, rabbitmq.HandlerCount(c), "failed start must not register its handler")
			require.NoError(t, c.Subscribe("evt.a", collect(got)))
			assert.Equal(t, 1, rabbitmq.HandlerCount(c))

			_, ch := rawChannel(t)
			publishRaw(t, ch, ex, "evt.a", amqp.Publishing{Body: []byte(`ok`)})
			assert.Equal(t, `ok`, string(next(t, got).body))
			// The first registered match handles a message, so a leaked handler would have taken it.
			assert.Zero(t, leaked.Load(), "the failed Subscribe's handler must never fire")
		})
	}
}

// The dead-letter hook runs once per dead-lettered message, after the retries, with the message's
// routing key, payload, last error and the delivery's user id; a message that succeeds never
// reaches it.
func TestConsumer_DeadLetterHookRunsOnceAfterTheRetries(t *testing.T) {
	type call struct {
		key, body, user string
		err             error
	}
	hookCalls := make(chan call, 4)
	var calls callLog
	_, ex, q := startConsumer(t, "evt.hook", func(_ context.Context, p []byte) error {
		calls.add()
		if string(p) == "ok" {
			return nil
		}
		return assert.AnError
	}, rabbitmq.WithRetryBackoff(testBackoff),
		rabbitmq.WithDeadLetterHook(func(ctx context.Context, key string, body []byte, err error) {
			user, _ := ctx.Value(rabbitmq.ContextKeyUserID).(string)
			hookCalls <- call{key, string(body), user, err}
		}))
	_, ch := rawChannel(t)

	publishRaw(t, ch, ex, "evt.hook", amqp.Publishing{Body: []byte(`ok`)})
	publishRaw(t, ch, ex, "evt.hook", amqp.Publishing{Body: []byte(`bad`), Headers: amqp.Table{rabbitmq.HeaderUserID: "alice"}})

	assert.Equal(t, `bad`, string(awaitDLQ(t, ch, q).Body))
	select {
	case c := <-hookCalls:
		assert.Equal(t, call{"evt.hook", "bad", "alice", assert.AnError}, c)
	case <-time.After(waitFor):
		t.Fatal("dead-letter hook not called")
	}
	assert.Equal(t, 5, calls.count(), "1 ok + 4 attempts of the failing message")
	assert.Empty(t, hookCalls, "the hook runs once, and not for the message that succeeded")
}

// A dead-letter hook that panics must not crash the consumer: the message is still rejected to
// the dead-letter queue and the next message is processed.
func TestConsumer_PanickingDeadLetterHookIsRecovered(t *testing.T) {
	handled := make(chan string, 4)
	_, ex, q := startConsumer(t, "evt.hookpanic", func(_ context.Context, p []byte) error {
		if string(p) == "bad" {
			return rabbitmq.Permanent(assert.AnError)
		}
		handled <- string(p)
		return nil
	}, rabbitmq.WithRetryBackoff(testBackoff),
		rabbitmq.WithDeadLetterHook(func(context.Context, string, []byte, error) {
			panic("hook boom")
		}))
	_, ch := rawChannel(t)

	publishRaw(t, ch, ex, "evt.hookpanic", amqp.Publishing{Body: []byte(`bad`)})
	assert.Equal(t, `bad`, string(awaitDLQ(t, ch, q).Body))
	publishRaw(t, ch, ex, "evt.hookpanic", amqp.Publishing{Body: []byte(`next`)})
	select {
	case got := <-handled:
		assert.Equal(t, "next", got)
	case <-time.After(waitFor):
		t.Fatal("consumer did not process the message after the hook panicked")
	}
}
