package amqpconn_test

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"tmf/services/qualification/internal/infrastructure/amqpconn"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tcrabbit "github.com/testcontainers/testcontainers-go/modules/rabbitmq"
)

var (
	once sync.Once
	url  string
	err  error
	rmq  *tcrabbit.RabbitMQContainer
)

// TestMain terminates the shared broker container before exiting.
func TestMain(m *testing.M) {
	code := m.Run()
	if rmq != nil {
		_ = rmq.Terminate(context.Background())
	}
	os.Exit(code)
}

// brokerReadyTimeout bounds how long the shared broker may take to accept its first AMQP
// handshake after the container reports started.
const brokerReadyTimeout = time.Minute

// awaitBroker polls a real AMQP handshake until it succeeds or the deadline passes. The
// container's log-based wait strategy can report ready before the AMQP listener completes a
// handshake on a loaded CI runner, and the shared start-up result is cached, so one early
// failed dial would fail every test that uses the broker.
func awaitBroker(url string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		conn, e := amqp.Dial(url)
		if e == nil {
			return conn.Close()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("broker not accepting AMQP connections after %s: %w", timeout, e)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func brokerURL(t *testing.T) string {
	t.Helper()
	once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		c, e := tcrabbit.Run(ctx, "rabbitmq:3.12-management",
			tcrabbit.WithAdminUsername("guest"), tcrabbit.WithAdminPassword("guest"))
		if c != nil {
			rmq = c
		}
		if e != nil {
			err = fmt.Errorf("cannot start rabbitmq container (no container runtime?): %w", e)
			return
		}
		url, err = c.AmqpURL(ctx)
		if err != nil {
			err = fmt.Errorf("cannot read rabbitmq AMQP URL: %w", err)
			return
		}
		if e := awaitBroker(url, brokerReadyTimeout); e != nil {
			err = fmt.Errorf("rabbitmq container started but the broker is not ready: %w", e)
		}
	})
	require.NoError(t, err, "shared rabbitmq broker unavailable")
	return url
}

func TestDial_Unreachable(t *testing.T) {
	conn, err := amqpconn.Dial("amqp://guest:guest@127.0.0.1:1/")
	assert.Error(t, err)
	assert.Nil(t, conn)
}

func TestDial_ChannelLifecycle(t *testing.T) {
	conn, err := amqpconn.Dial(brokerURL(t))
	require.NoError(t, err)

	ch, err := conn.Channel()
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclare("ex.amqpconn.test", "topic", false, true, false, false, nil))
	require.NoError(t, ch.Close())

	require.NoError(t, conn.Close())

	ch, err = conn.Channel()
	assert.Error(t, err, "a closed connection cannot open channels")
	assert.Nil(t, ch)
}

func TestDialNamed_SetsConnectionName(t *testing.T) {
	conn, err := amqpconn.DialNamed(brokerURL(t), "tmf-test-named")
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	assert.Equal(t, "tmf-test-named", amqpconn.Underlying(conn).Config.Properties["connection_name"])
}

func TestDialNamed_Unreachable(t *testing.T) {
	conn, err := amqpconn.DialNamed("amqp://guest:guest@127.0.0.1:1/", "x")
	require.Error(t, err)
	assert.Nil(t, conn)
}

func TestAwaitBroker_TimesOutWhenUnreachable(t *testing.T) {
	err := awaitBroker("amqp://guest:guest@127.0.0.1:1/", 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not accepting AMQP connections")
}
