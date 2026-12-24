package rabbitmq_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/health"
	"tmf/pkg/rabbitmq"
)

// supervisedConsumers supervises a setup that runs one consumer per queue name on conn, and
// returns the supervisor and the consumers (so a test can Close one).
func supervisedConsumers(t *testing.T, ex string, queues ...string) (*rabbitmq.Supervisor, []rabbitmq.Consumer) {
	t.Helper()
	var consumers []rabbitmq.Consumer
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		for _, q := range queues {
			c, err := rabbitmq.NewConsumerWithConnection(conn, ex, q)
			if err != nil {
				return nil, err
			}
			consumers = append(consumers, c)
			if err := c.Subscribe("evt.#", func(context.Context, []byte) error { return nil }); err != nil {
				return nil, err
			}
		}
		return func() {
			for _, c := range consumers {
				_ = c.Close()
			}
		}, nil
	}
	conn, err := rabbitmq.DialNamed(amqpURL, "tmf-test-progress")
	require.NoError(t, err)
	sup, err := rabbitmq.Supervise(conn, func() (*amqp.Connection, error) { return rabbitmq.DialNamed(amqpURL, "tmf-test-progress") }, setup)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sup.Close() })
	return sup, consumers
}

// A consumer whose queue is deleted is cancelled by the broker while the connection stays up:
// the delivery stream ends, nothing resubscribes it, and the supervisor must say so.
func TestSupervisor_ConsumersHealthyTurnsFalseWhenAConsumerStops(t *testing.T) {
	ex, q1, q2 := uniq("ex.prog"), uniq("q.prog1"), uniq("q.prog2")
	sup, _ := supervisedConsumers(t, ex, q1, q2)
	assert.True(t, sup.ConsumersHealthy())

	_, ch := rawChannel(t)
	_, err := ch.QueueDelete(q2, false, false, false)
	require.NoError(t, err)

	require.Eventually(t, func() bool { return !sup.ConsumersHealthy() }, waitFor, 20*time.Millisecond,
		"a consumer that stopped receiving must turn the signal red")
	assert.False(t, sup.Conn().IsClosed(), "the connection itself is still open: only the consumer signal shows it")
}

// An idle queue delivers nothing and is healthy: the signal is the consume loop, not delivery age.
func TestSupervisor_ConsumersHealthyStaysTrueOnAnIdleQueue(t *testing.T) {
	sup, _ := supervisedConsumers(t, uniq("ex.prog"), uniq("q.prog"))
	time.Sleep(500 * time.Millisecond)
	assert.True(t, sup.ConsumersHealthy())
}

// A consumer ended by Close is a deliberate stop, not a stall.
func TestSupervisor_ConsumersHealthyIgnoresClosedConsumers(t *testing.T) {
	sup, consumers := supervisedConsumers(t, uniq("ex.prog"), uniq("q.prog"))
	require.NoError(t, consumers[0].Close())
	time.Sleep(200 * time.Millisecond)
	assert.True(t, sup.ConsumersHealthy())
}

// While the connection is gone the supervisor is rebuilding: that is reported by Conn, and the
// consumer signal stays green so liveness does not restart pods during a broker outage.
func TestSupervisor_ConsumersHealthyIsTrueWithoutAnOpenConnection(t *testing.T) {
	sup, _ := supervisedConsumers(t, uniq("ex.prog"), uniq("q.prog"))
	require.NoError(t, sup.Conn().Close())
	assert.True(t, sup.ConsumersHealthy())
}

// The probe a service wires (health.New(...).WithConsumers(sup.ConsumersHealthy)) over a real
// broker: an idle but running consumer is UP, a consumer the broker cancelled turns both probes
// red while the connection is still open.
func TestHealthProbes_StoppedConsumerTurnsProbesRed(t *testing.T) {
	ex, q := uniq("ex.prog"), uniq("q.prog")
	sup, _ := supervisedConsumers(t, ex, q)
	h := health.New(func(context.Context) error { return nil }, sup.Conn).WithConsumers(sup.ConsumersHealthy).Handler()
	status := func(path string) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Code
	}
	assert.Equal(t, http.StatusOK, status("/healthz"))
	assert.Equal(t, http.StatusOK, status("/readyz"))

	_, ch := rawChannel(t)
	_, err := ch.QueueDelete(q, false, false, false)
	require.NoError(t, err)

	require.Eventually(t, func() bool { return status("/healthz") == http.StatusServiceUnavailable }, waitFor, 20*time.Millisecond)
	assert.Equal(t, http.StatusServiceUnavailable, status("/readyz"))
	assert.False(t, sup.Conn().IsClosed())
}

// An unsupervised connection lost without closing its consumers must not pin its registry entry.
func TestConsumerRegistryReleasesEntryWhenConnectionCloses(t *testing.T) {
	before := rabbitmq.TrackedConsumerConns()
	conn, err := rabbitmq.DialNamed(amqpURL, "tmf-test-registry")
	require.NoError(t, err)
	_, err = rabbitmq.NewConsumerWithConnection(conn, uniq("ex"), uniq("q"))
	require.NoError(t, err)
	assert.Equal(t, before+1, rabbitmq.TrackedConsumerConns())

	require.NoError(t, conn.Close()) // the consumer is never closed
	require.Eventually(t, func() bool { return rabbitmq.TrackedConsumerConns() == before }, waitFor, 20*time.Millisecond,
		"the registry must drop a closed connection's consumers")
}
