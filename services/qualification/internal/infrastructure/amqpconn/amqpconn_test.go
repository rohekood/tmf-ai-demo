package amqpconn_test

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"tmf/services/qualification/internal/infrastructure/amqpconn"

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
			err = e
			return
		}
		url, err = c.AmqpURL(ctx)
	})
	require.NoError(t, err, "cannot start rabbitmq (no container runtime?)")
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
