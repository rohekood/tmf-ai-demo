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

// blockingHandler signals entered, then blocks until release is closed and returns nil.
func blockingHandler(entered chan<- struct{}, release <-chan struct{}) rabbitmq.ConsumerHandler {
	return func(context.Context, []byte) error {
		entered <- struct{}{}
		<-release
		return nil
	}
}

// closeAsync runs c.Close in the background and returns a channel with the time it took.
func closeAsync(t *testing.T, c rabbitmq.Consumer) <-chan time.Duration {
	t.Helper()
	took := make(chan time.Duration, 1)
	start := time.Now()
	go func() {
		assert.NoError(t, c.Close())
		took <- time.Since(start)
	}()
	return took
}

// closeAsyncDead is closeAsync for a consumer whose connection is dead: Close reports the closed
// channel, which is expected, and the test only cares how long it took.
func closeAsyncDead(c rabbitmq.Consumer) <-chan time.Duration {
	took := make(chan time.Duration, 1)
	start := time.Now()
	go func() {
		_ = c.Close()
		took <- time.Since(start)
	}()
	return took
}

// A handler that is running when Close starts and succeeds inside the grace period is acked, not
// redelivered: Close waits for it. The default grace and a negative (ignored) option both apply.
func TestConsumer_CloseWaitsForTheRunningHandlerToAck(t *testing.T) {
	for name, opts := range map[string][]rabbitmq.ConsumerOption{
		"default grace":    nil,
		"negative ignored": {rabbitmq.WithShutdownGrace(-time.Second)},
	} {
		t.Run(name, func(t *testing.T) {
			entered, release := make(chan struct{}, 1), make(chan struct{})
			c, ex, q := startConsumer(t, "evt.drain", blockingHandler(entered, release), opts...)
			_, ch := rawChannel(t)
			publishRaw(t, ch, ex, "evt.drain", amqp.Publishing{Body: []byte(`1`)})
			<-entered

			took := closeAsync(t, c)
			select {
			case <-took:
				t.Fatal("Close returned while the handler was still running")
			case <-time.After(200 * time.Millisecond):
			}
			close(release) // the handler succeeds inside the grace period
			select {
			case <-took:
			case <-time.After(waitFor):
				t.Fatal("Close did not return after the handler finished")
			}
			assert.Equal(t, 0, readyMessages(t, ch, q), "the handled message is acked, not requeued")
		})
	}
}

// A handler that overruns the grace is abandoned: Close returns within grace + epsilon and the
// unacked message is redelivered.
func TestConsumer_CloseAbandonsAHandlerThatOverrunsTheGrace(t *testing.T) {
	const grace = 300 * time.Millisecond
	entered, release := make(chan struct{}, 1), make(chan struct{})
	c, ex, q := startConsumer(t, "evt.overrun", blockingHandler(entered, release), rabbitmq.WithShutdownGrace(grace))
	t.Cleanup(func() { close(release) })
	_, ch := rawChannel(t)
	publishRaw(t, ch, ex, "evt.overrun", amqp.Publishing{Body: []byte(`1`)})
	<-entered

	select {
	case took := <-closeAsync(t, c):
		assert.GreaterOrEqual(t, took, grace, "Close waits the whole grace for a running handler")
		assert.Less(t, took, grace+time.Second, "Close is bounded by the grace")
	case <-time.After(waitFor):
		t.Fatal("Close is not bounded by the grace period")
	}
	require.Eventually(t, func() bool { return readyMessages(t, ch, q) == 1 }, waitFor, 20*time.Millisecond,
		"the abandoned message is redelivered")
}

// WithShutdownGrace(0) keeps the old behaviour: Close does not wait at all.
func TestConsumer_ZeroGraceClosesWithoutWaiting(t *testing.T) {
	entered, release := make(chan struct{}, 1), make(chan struct{})
	c, ex, q := startConsumer(t, "evt.nograce", blockingHandler(entered, release), rabbitmq.WithShutdownGrace(0))
	t.Cleanup(func() { close(release) })
	_, ch := rawChannel(t)
	publishRaw(t, ch, ex, "evt.nograce", amqp.Publishing{Body: []byte(`1`)})
	<-entered

	select {
	case took := <-closeAsync(t, c):
		assert.Less(t, took, time.Second)
	case <-time.After(waitFor):
		t.Fatal("Close waited although the grace is 0")
	}
	require.Eventually(t, func() bool { return readyMessages(t, ch, q) == 1 }, waitFor, 20*time.Millisecond)
}

// When the connection is already dead, the ack cannot be sent and the broker has requeued the
// delivery, so Close must not sit out the grace (Supervisor.watch calls stop() on connection loss).
func TestConsumer_CloseDoesNotWaitOnAClosedConnection(t *testing.T) {
	entered, release := make(chan struct{}, 1), make(chan struct{})
	c, ex, _ := startConsumer(t, "evt.deadconn", blockingHandler(entered, release), rabbitmq.WithShutdownGrace(10*time.Second))
	t.Cleanup(func() { close(release) })
	_, ch := rawChannel(t)
	publishRaw(t, ch, ex, "evt.deadconn", amqp.Publishing{Body: []byte(`1`)})
	<-entered

	_ = rabbitmq.ConsumerConn(c).Close()
	select {
	case took := <-closeAsyncDead(c):
		assert.Less(t, took, 500*time.Millisecond)
	case <-time.After(waitFor):
		t.Fatal("Close waited for a handler on a closed connection")
	}
}

// The connection dying while Close is already waiting ends the wait at once.
func TestConsumer_CloseStopsWaitingWhenTheConnectionDiesDuringTheWait(t *testing.T) {
	entered, release := make(chan struct{}, 1), make(chan struct{})
	c, ex, _ := startConsumer(t, "evt.dieswait", blockingHandler(entered, release), rabbitmq.WithShutdownGrace(10*time.Second))
	t.Cleanup(func() { close(release) })
	_, ch := rawChannel(t)
	publishRaw(t, ch, ex, "evt.dieswait", amqp.Publishing{Body: []byte(`1`)})
	<-entered

	start := time.Now()
	took := closeAsyncDead(c)
	select {
	case <-took:
		t.Fatal("Close returned while the connection was still healthy")
	case <-time.After(200 * time.Millisecond):
	}
	_ = rabbitmq.ConsumerConn(c).Close()
	select {
	case <-took:
		assert.Less(t, time.Since(start), 2*time.Second)
	case <-time.After(waitFor):
		t.Fatal("Close kept waiting after the connection died")
	}
}

// Close must not be called from the consumer's own handler: it waits for that handler, i.e. for
// itself, so it sits out the whole grace before closing the channel. The wait is bounded (no
// deadlock), which this pins; the README and the WithShutdownGrace doc say not to do it.
func TestConsumer_CloseFromItsOwnHandlerWaitsTheWholeGraceThenReturns(t *testing.T) {
	const grace = 300 * time.Millisecond
	self := make(chan rabbitmq.Consumer, 1)
	took := make(chan time.Duration, 1)
	handler := func(context.Context, []byte) error {
		c := <-self
		start := time.Now()
		_ = c.Close()
		took <- time.Since(start)
		return nil
	}
	c, ex, _ := startConsumer(t, "evt.selfclose", handler, rabbitmq.WithShutdownGrace(grace))
	_, ch := rawChannel(t)
	self <- c
	publishRaw(t, ch, ex, "evt.selfclose", amqp.Publishing{Body: []byte(`1`)})

	select {
	case d := <-took:
		assert.GreaterOrEqual(t, d, grace, "Close inside the handler waits for itself for the whole grace")
		assert.Less(t, d, grace+3*time.Second, "the wait is bounded, not a deadlock")
	case <-time.After(waitFor):
		t.Fatal("Close called from the consumer's own handler never returned")
	}
}
