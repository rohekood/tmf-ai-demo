package peerguard_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tcrabbit "github.com/testcontainers/testcontainers-go/modules/rabbitmq"

	"tmf/services/geo-address/internal/adapter/peerguard"
)

var brokerURL string

func TestMain(m *testing.M) { os.Exit(run(m)) }

func run(m *testing.M) int {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c, err := tcrabbit.Run(ctx, "rabbitmq:3.12-management")
	if err != nil {
		println("cannot start rabbitmq (no container runtime?):", err.Error())
		return 1
	}
	defer func() { _ = c.Terminate(context.Background()) }()
	if brokerURL, err = c.AmqpURL(ctx); err != nil {
		println(err.Error())
		return 1
	}
	return m.Run()
}

func dial(t *testing.T) *amqp.Connection {
	t.Helper()
	conn, err := amqp.Dial(brokerURL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// consume declares queue and attaches a consumer to it, as mock-gis does.
func consume(t *testing.T, queue string) {
	t.Helper()
	ch, err := dial(t).Channel()
	require.NoError(t, err)
	_, err = ch.QueueDeclare(queue, false, false, false, false, nil)
	require.NoError(t, err)
	_, err = ch.Consume(queue, "", true, false, false, false, nil)
	require.NoError(t, err)
}

func TestConsumers(t *testing.T) {
	conn := dial(t)

	n, err := peerguard.Consumers(conn, "q.peer.missing")
	require.NoError(t, err)
	assert.Zero(t, n, "a queue that does not exist has no consumers")
	_, err = conn.Channel()
	assert.NoError(t, err, "asking about a missing queue leaves the connection usable")

	ch, err := conn.Channel()
	require.NoError(t, err)
	_, err = ch.QueueDeclare("q.peer.idle", false, false, false, false, nil)
	require.NoError(t, err)
	n, err = peerguard.Consumers(conn, "q.peer.idle")
	require.NoError(t, err)
	assert.Zero(t, n)

	consume(t, "q.peer.busy")
	n, err = peerguard.Consumers(conn, "q.peer.busy")
	require.NoError(t, err)
	assert.Equal(t, 1, n)
}

func TestConsumersFailures(t *testing.T) {
	conn := dial(t)
	_, err := peerguard.Consumers(conn, strings.Repeat("x", 300)) // over the 255-byte name limit
	assert.ErrorContains(t, err, "failed to inspect queue")

	closed := dial(t)
	require.NoError(t, closed.Close())
	_, err = peerguard.Consumers(closed, "q.peer.busy")
	assert.ErrorContains(t, err, "failed to open channel")
}

func TestCheck(t *testing.T) {
	conn := dial(t)
	assert.NoError(t, peerguard.Check(conn, "q.check.idle"))

	consume(t, "q.check.busy")
	err := peerguard.Check(conn, "q.check.busy")
	assert.ErrorIs(t, err, peerguard.ErrPeerActive)
	assert.ErrorContains(t, err, "q.check.busy")

	require.NoError(t, conn.Close())
	err = peerguard.Check(conn, "q.check.busy")
	assert.Error(t, err)
	assert.NotErrorIs(t, err, peerguard.ErrPeerActive)
}

func TestWatchReportsThePeerOnceItAppears(t *testing.T) {
	conn := dial(t)
	got := make(chan error, 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		peerguard.Watch(ctx, func() *amqp.Connection { return conn }, "q.watch.peer", 20*time.Millisecond, func(err error) { got <- err })
	}()

	select {
	case err := <-got:
		t.Fatalf("reported a conflict while the peer was absent: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	consume(t, "q.watch.peer")
	select {
	case err := <-got:
		assert.ErrorIs(t, err, peerguard.ErrPeerActive)
	case <-time.After(5 * time.Second):
		t.Fatal("peer was not reported")
	}
	<-done // Watch returns after reporting
}

func TestWatchToleratesBrokerErrorsAndStopsWithItsContext(t *testing.T) {
	conn := dial(t)
	require.NoError(t, conn.Close()) // every check fails: not a conflict
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		peerguard.Watch(ctx, func() *amqp.Connection { return conn }, "q.watch.x", 10*time.Millisecond,
			func(error) { t.Error("a broker error is not a conflict") })
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Watch did not stop with its context")
	}
}
