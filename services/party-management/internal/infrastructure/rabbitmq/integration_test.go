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
	waitWatchers(t, mgr)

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

	// The loop must stop dialling once it noticed the manager is closed: after its watcher
	// exited no further dial may happen.
	waitWatchers(t, mgr)
	dialsAtExit := func() int {
		mu.Lock()
		defer mu.Unlock()
		return dials
	}
	atExit := dialsAtExit()
	assert.Never(t, func() bool { return dialsAtExit() != atExit }, 300*time.Millisecond, 20*time.Millisecond)
}

// waitWatchers fails unless every connection watcher goroutine exits in time.
func waitWatchers(t *testing.T, mgr *ConnectionManager) {
	t.Helper()
	done := make(chan struct{})
	go func() { mgr.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("connection watcher goroutine did not exit")
	}
}

// TestConnectionManager_Close_DoesNotWaitForDial proves Connect dials outside the lock: Close
// returns while a dial is still in flight, and the connection that dial eventually produces is
// closed instead of installed.
func TestConnectionManager_Close_DoesNotWaitForDial(t *testing.T) {
	url := setupRabbitMQ(t)
	if url == "" {
		return
	}

	dialing := make(chan struct{})
	release := make(chan struct{})
	dialed := make(chan *amqp.Connection, 1)
	dialFn := func(u string) (*amqp.Connection, error) {
		close(dialing)
		<-release
		conn, err := amqp.Dial(u)
		dialed <- conn
		return conn, err
	}

	mgr := NewConnectionManager(url, dialFn)
	connectErr := make(chan error, 1)
	go func() { connectErr <- mgr.Connect() }()
	<-dialing

	closeDone := make(chan error, 1)
	go func() { closeDone <- mgr.Close() }()
	select {
	case err := <-closeDone:
		assert.NoError(t, err)
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("Close blocked on the in-flight dial")
	}
	assert.Nil(t, mgr.GetConnection())

	close(release)
	require.ErrorIs(t, <-connectErr, errManagerClosed)
	conn := <-dialed
	require.NotNil(t, conn)
	assert.True(t, conn.IsClosed(), "connection dialled after Close must be closed")
	assert.Nil(t, mgr.GetConnection())
	assert.Nil(t, mgr.GetChannel())
}

// TestConnectionManager_Close_DuringBackoff proves the retry wait honours Close: with a very long
// retryDelay, Close still ends the watcher goroutine promptly.
func TestConnectionManager_Close_DuringBackoff(t *testing.T) {
	url := setupRabbitMQ(t)
	if url == "" {
		return
	}

	mgr := NewConnectionManager(url)
	mgr.retryDelay = time.Hour
	require.NoError(t, mgr.Connect())
	first := mgr.GetConnection()

	killConnections(t)
	require.Eventually(t, first.IsClosed, 30*time.Second, 20*time.Millisecond)
	// The watcher is in (or about to enter) its hour-long backoff wait; Close must end it from
	// either point, so there is no need to sequence on the exact moment it starts waiting.

	start := time.Now()
	_ = mgr.Close() // the broker already dropped the connection, so this reports an error
	waitWatchers(t, mgr)
	assert.Less(t, time.Since(start), 5*time.Second)
}

// TestConnectionManager_Connect_SupersedesPrevious records the decision for a second Connect:
// it succeeds, installs the new connection, and closes the old channel and connection; the old
// watcher goroutine exits instead of leaking.
func TestConnectionManager_Connect_SupersedesPrevious(t *testing.T) {
	url := setupRabbitMQ(t)
	if url == "" {
		return
	}

	mgr := NewConnectionManager(url)
	require.NoError(t, mgr.Connect())
	oldConn, oldCh := mgr.GetConnection(), mgr.GetChannel()

	require.NoError(t, mgr.Connect())
	newConn := mgr.GetConnection()
	assert.NotSame(t, oldConn, newConn)
	assert.True(t, oldConn.IsClosed())
	assert.True(t, oldCh.IsClosed())
	assert.False(t, newConn.IsClosed())
	assert.False(t, mgr.GetChannel().IsClosed())

	// The old watcher exits on its own once its connection is closed; only the new one is left,
	// and Close ends that too.
	require.NoError(t, mgr.Close())
	waitWatchers(t, mgr)
}

// TestConnectionManager_Reconnect_SupersededByConnect: a reconnect loop whose connection was
// replaced by an external Connect stops instead of replacing the newer connection.
func TestConnectionManager_Reconnect_SupersededByConnect(t *testing.T) {
	url := setupRabbitMQ(t)
	if url == "" {
		return
	}

	var mu sync.Mutex
	dials := 0
	dialFn := func(u string) (*amqp.Connection, error) {
		mu.Lock()
		dials++
		mu.Unlock()
		return amqp.Dial(u)
	}
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return dials
	}

	mgr := NewConnectionManager(url, dialFn)
	mgr.retryDelay = time.Second
	require.NoError(t, mgr.Connect())
	first := mgr.GetConnection()

	killConnections(t)
	require.Eventually(t, first.IsClosed, 30*time.Second, 20*time.Millisecond)
	// The watcher is now waiting out its retry delay; an external Connect takes over.
	require.NoError(t, mgr.Connect())
	second := mgr.GetConnection()
	require.NotSame(t, first, second)

	// Across the whole retry delay (and beyond) the old loop must neither dial nor replace the
	// connection.
	assert.Never(t, func() bool {
		return count() != 2 || mgr.GetConnection() != second || second.IsClosed()
	}, 1500*time.Millisecond, 20*time.Millisecond)
	require.NoError(t, mgr.Close())
	waitWatchers(t, mgr)
}

// TestConnectionManager_Reconnect_ConnectLandsDuringDial closes the isStale/Connect gap: an
// external Connect that lands while the reconnect loop is dialling (after the loop's staleness
// check) must win; the loop's fresh connection is closed instead of replacing the newer one.
func TestConnectionManager_Reconnect_ConnectLandsDuringDial(t *testing.T) {
	url := setupRabbitMQ(t)
	if url == "" {
		return
	}

	var mgr *ConnectionManager
	var mu sync.Mutex
	dials, injected := 0, false
	var loopConn *amqp.Connection
	dialFn := func(u string) (*amqp.Connection, error) {
		mu.Lock()
		dials++
		inject := dials == 2 && !injected // the reconnect loop's dial
		if inject {
			injected = true
		}
		mu.Unlock()
		if inject {
			// The external Connect runs while the loop is mid-dial.
			if err := mgr.Connect(); err != nil {
				return nil, err
			}
		}
		c, err := amqp.Dial(u)
		if inject {
			mu.Lock()
			loopConn = c
			mu.Unlock()
		}
		return c, err
	}

	mgr = NewConnectionManager(url, dialFn)
	mgr.retryDelay = 10 * time.Millisecond
	require.NoError(t, mgr.Connect())
	first := mgr.GetConnection()

	killConnections(t)
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return loopConn != nil && loopConn.IsClosed()
	}, 30*time.Second, 20*time.Millisecond, "the loop's superseded connection must be closed")

	installed := mgr.GetConnection()
	assert.NotSame(t, first, installed)
	mu.Lock()
	assert.NotSame(t, loopConn, installed, "the loop must not overwrite the externally installed connection")
	mu.Unlock()
	assert.False(t, installed.IsClosed())
	assert.False(t, mgr.GetChannel().IsClosed())
	select {
	case <-mgr.ReconnectNotify():
		t.Fatal("a superseded reconnect must not announce itself")
	default:
	}
	require.NoError(t, mgr.Close())
	waitWatchers(t, mgr)
}
