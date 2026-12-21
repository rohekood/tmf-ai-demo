package rabbitmq

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	rmqContainer "github.com/testcontainers/testcontainers-go/modules/rabbitmq"

	"tmf/services/party-management/internal/domain"
)

var (
	sharedRabbit    *rmqContainer.RabbitMQContainer
	sharedRabbitURL string
	sharedRabbitErr error
	sharedRabbitMu  sync.Once
)

// TestMain terminates the shared RabbitMQ container after the whole package ran
// (Ryuk is disabled, so nothing else would remove it).
func TestMain(m *testing.M) {
	code := m.Run()
	if sharedRabbit != nil {
		if err := sharedRabbit.Terminate(context.Background()); err != nil {
			fmt.Fprintf(os.Stderr, "failed to terminate rabbitmq container: %v\n", err)
		}
	}
	os.Exit(code)
}

// setupRabbitMQ returns the AMQP URL of a RabbitMQ container shared by every
// test in this package (started on first use).
func setupRabbitMQ(t *testing.T) string {
	t.Helper()

	sharedRabbitMu.Do(func() {
		defer func() {
			if r := recover(); r != nil {
				sharedRabbitErr = fmt.Errorf("testcontainers panic: %v", r)
			}
		}()
		ctx := context.Background()
		container, err := rmqContainer.Run(ctx, "rabbitmq:3-management")
		if container != nil {
			sharedRabbit = container
		}
		if err != nil {
			sharedRabbitErr = err
			return
		}
		sharedRabbitURL, sharedRabbitErr = container.AmqpURL(ctx)
	})

	if sharedRabbitErr != nil {
		t.Skipf("Skipping test: RabbitMQ container unavailable: %v", sharedRabbitErr)
		return ""
	}
	return sharedRabbitURL
}

func TestConnectionManager_Connect_Success(t *testing.T) {
	url := setupRabbitMQ(t)
	if url == "" {
		return
	}

	mgr := NewConnectionManager(url)
	err := mgr.Connect()
	assert.NoError(t, err)
	assert.NotNil(t, mgr.GetConnection())
	assert.NotNil(t, mgr.GetChannel())

	err = mgr.Close()
	assert.NoError(t, err)
}

func TestConnectionManager_Close_WithConnectionAndChannel(t *testing.T) {
	url := setupRabbitMQ(t)
	if url == "" {
		return
	}

	mgr := NewConnectionManager(url)
	require.NoError(t, mgr.Connect())

	assert.NotNil(t, mgr.GetConnection())
	assert.NotNil(t, mgr.GetChannel())

	err := mgr.Close()
	assert.NoError(t, err)
}

func TestConnectionManager_Connect_ChannelError(t *testing.T) {
	// Inject a dialFn that returns a closed connection to trigger channel error
	dialFn := func(url string) (*amqp.Connection, error) {
		conn, err := amqp.Dial(url)
		if err != nil {
			return nil, err
		}
		// Close the connection immediately so Channel() fails
		_ = conn.Close()
		return conn, nil
	}

	url := setupRabbitMQ(t)
	if url == "" {
		return
	}

	mgr := NewConnectionManager(url, dialFn)
	err := mgr.Connect()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to open channel")
}

func TestPublisher_NewPublisher_Success(t *testing.T) {
	url := setupRabbitMQ(t)
	if url == "" {
		return
	}

	conn, err := amqp.Dial(url)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	pub, err := NewPublisher(conn)
	assert.NoError(t, err)
	assert.NotNil(t, pub)

	err = pub.Close()
	assert.NoError(t, err)
}

func TestPublisher_Publish_Success(t *testing.T) {
	url := setupRabbitMQ(t)
	if url == "" {
		return
	}

	conn, err := amqp.Dial(url)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	pub, err := NewPublisher(conn)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	// Declare exchange
	ch, err := pub.GetChannel()
	require.NoError(t, err)
	err = ch.ExchangeDeclare("test.exchange", "topic", false, true, false, false, nil)
	require.NoError(t, err)

	// Publish a message
	ctx := context.Background()
	err = pub.Publish(ctx, "test.exchange", "test.key", map[string]string{"key": "value"})
	assert.NoError(t, err)
}

func TestPublisher_Publish_WithContextHeaders(t *testing.T) {
	url := setupRabbitMQ(t)
	if url == "" {
		return
	}

	conn, err := amqp.Dial(url)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	pub, err := NewPublisher(conn)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	ch, err := pub.GetChannel()
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclare("test.exchange2", "topic", false, true, false, false, nil))
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(q.Name, "test.key2", "test.exchange2", false, nil))

	ctx := context.WithValue(context.Background(), domain.UserContextKey, "test-user")
	ctx = context.WithValue(ctx, domain.AuthContextKey, "Bearer token")

	require.NoError(t, pub.Publish(ctx, "test.exchange2", "test.key2", "hello"))

	var msg amqp.Delivery
	require.Eventually(t, func() bool {
		var ok bool
		msg, ok, err = ch.Get(q.Name, true)
		return err == nil && ok
	}, 5*time.Second, 50*time.Millisecond)
	assert.Equal(t, "test-user", msg.Headers["user"])
	assert.Equal(t, "Bearer token", msg.Headers["Authorization"])
	assert.JSONEq(t, `"hello"`, string(msg.Body))
}

func TestPublisher_GetChannel_Success(t *testing.T) {
	url := setupRabbitMQ(t)
	if url == "" {
		return
	}

	conn, err := amqp.Dial(url)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	pub, err := NewPublisher(conn)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	ch, err := pub.GetChannel()
	assert.NoError(t, err)
	assert.NotNil(t, ch)
}

func TestConnectionManager_HandleReconnect_ContextCancel(t *testing.T) {
	url := setupRabbitMQ(t)
	if url == "" {
		return
	}

	mgr := NewConnectionManager(url)
	require.NoError(t, mgr.Connect())

	// Cancel context and wait for handleReconnect to exit
	mgr.cancel()
	time.Sleep(100 * time.Millisecond)

	err := mgr.Close()
	assert.NoError(t, err)
}

func TestPublisher_NewPublisher_Error_Integration(t *testing.T) {
	url := setupRabbitMQ(t)
	if url == "" {
		return
	}
	conn, err := amqp.Dial(url)
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	pub, err := NewPublisher(conn)
	assert.ErrorIs(t, err, amqp.ErrClosed)
	assert.Nil(t, pub)
}

func TestPublisher_Publish_PublishError_Integration(t *testing.T) {
	url := setupRabbitMQ(t)
	if url == "" {
		return
	}
	conn, err := amqp.Dial(url)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	pub, err := NewPublisher(conn)
	require.NoError(t, err)

	// Close the channel to force PublishWithContext to fail
	_ = pub.Close()

	err = pub.Publish(context.Background(), "ex", "rk", map[string]string{"a": "b"})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to publish message")
}

// killConnections makes the broker drop every client connection with an error,
// which is what triggers the manager's reconnect loop.
func killConnections(t *testing.T) {
	t.Helper()
	code, _, err := sharedRabbit.Exec(context.Background(), []string{"rabbitmqctl", "close_all_connections", "test"})
	require.NoError(t, err)
	require.Equal(t, 0, code)
}

func waitReconnect(t *testing.T, mgr *ConnectionManager) {
	t.Helper()
	select {
	case <-mgr.ReconnectNotify():
	case <-time.After(30 * time.Second):
		t.Fatal("manager did not reconnect")
	}
}

// TestConnectionManager_Reconnect covers the reconnect loop: failed attempts
// are retried, a successful one is announced on ReconnectNotify (without
// blocking when nobody listens), and Close stops the loop.
func TestConnectionManager_Reconnect(t *testing.T) {
	url := setupRabbitMQ(t)
	if url == "" {
		return
	}

	var mu sync.Mutex
	dials := 0
	failedDial := make(chan struct{}, 4)
	failNext := 0
	dialFn := func(u string) (*amqp.Connection, error) {
		mu.Lock()
		dials++
		fail := failNext > 0
		if fail {
			failNext--
		}
		mu.Unlock()
		if fail {
			select {
			case failedDial <- struct{}{}:
			default:
			}
			return nil, errors.New("dial refused")
		}
		return amqp.Dial(u)
	}

	mgr := NewConnectionManager(url, dialFn)
	mgr.retryDelay = 10 * time.Millisecond
	require.NoError(t, mgr.Connect())
	first := mgr.GetConnection()

	// 1. One failed attempt, then a successful reconnect that is announced.
	mu.Lock()
	failNext = 1
	mu.Unlock()
	killConnections(t)
	<-failedDial
	require.Eventually(t, func() bool {
		c := mgr.GetConnection()
		return c != first && !c.IsClosed()
	}, 30*time.Second, 20*time.Millisecond)
	second := mgr.GetConnection()
	assert.NotSame(t, first, second)

	// 2. Second reconnect while the notification is still unread: must not block.
	killConnections(t)
	require.Eventually(t, func() bool {
		c := mgr.GetConnection()
		return c != second && c != nil && !c.IsClosed()
	}, 30*time.Second, 20*time.Millisecond)
	waitReconnect(t, mgr)

	// 3. Close while the loop is retrying stops it.
	mu.Lock()
	failNext = 1000
	mu.Unlock()
	killConnections(t)
	<-failedDial
	// The broker already dropped the connection, so closing it reports an error.
	_ = mgr.Close()
	assert.True(t, mgr.isClosed())

	// The loop must stop dialling once it noticed the manager is closed.
	stable := func() int {
		mu.Lock()
		defer mu.Unlock()
		return dials
	}
	require.Eventually(t, func() bool {
		before := stable()
		time.Sleep(100 * time.Millisecond)
		return stable() == before
	}, 10*time.Second, 10*time.Millisecond)
}
