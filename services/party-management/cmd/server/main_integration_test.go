package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	pgContainer "github.com/testcontainers/testcontainers-go/modules/postgres"
	rmqContainer "github.com/testcontainers/testcontainers-go/modules/rabbitmq"
	"github.com/testcontainers/testcontainers-go/wait"
	"gorm.io/gorm"

	"tmf/pkg/porttest"
	"tmf/pkg/rabbitmq"
	rabbitTransport "tmf/services/party-management/internal/transport/rabbitmq"
)

// The tests below run the service against real PostgreSQL and RabbitMQ
// containers, started once per package run and terminated by TestMain (Ryuk is
// disabled, so nothing else would remove them).

var (
	stackOnce sync.Once
	stackErr  error
	pgC       *pgContainer.PostgresContainer
	rmqC      *rmqContainer.RabbitMQContainer
	pgURL     string
	rabbitURL string
)

// productionSweep is the start-up erase of soft-deleted parties as main.go wires it; TestMain
// replaces it with a no-op (many tests run on a database handle that is not connected) and the tests
// of the sweep put this one back.
var productionSweep = sweepSoftDeleted

func TestMain(m *testing.M) {
	listenHTTP = kernelAssignedPort(listenHTTP)
	sweepSoftDeleted = func(context.Context, *rabbitTransport.Handlers) (int, int, error) { return 0, 0, nil }
	code := m.Run()
	ctx := context.Background()
	if pgC != nil {
		_ = pgC.Terminate(ctx)
	}
	if rmqC != nil {
		_ = rmqC.Terminate(ctx)
	}
	os.Exit(code)
}

func stack(t *testing.T) (postgresURL, amqpURL string) {
	t.Helper()
	stackOnce.Do(func() {
		defer func() {
			if r := recover(); r != nil {
				stackErr = fmt.Errorf("testcontainers panic: %v", r)
			}
		}()
		ctx := context.Background()
		var err error
		pgC, err = pgContainer.Run(ctx, "postgres:15",
			pgContainer.WithDatabase("testdb"),
			pgContainer.WithUsername("postgres"),
			pgContainer.WithPassword("postgres"),
			testcontainers.WithWaitStrategy(
				wait.ForLog("database system is ready to accept connections").
					WithOccurrence(2).WithStartupTimeout(60*time.Second)),
		)
		if err != nil {
			stackErr = err
			return
		}
		if pgURL, stackErr = pgC.ConnectionString(ctx, "sslmode=disable"); stackErr != nil {
			return
		}
		rmqC, err = rmqContainer.Run(ctx, "rabbitmq:3-management")
		if err != nil {
			stackErr = err
			return
		}
		rabbitURL, stackErr = rmqC.AmqpURL(ctx)
		if stackErr == nil {
			if e := awaitBroker(rabbitURL, brokerReadyTimeout); e != nil {
				stackErr = fmt.Errorf("rabbitmq container started but the broker is not ready: %w", e)
			}
		}
	})
	if stackErr != nil {
		t.Skipf("Skipping integration test: testcontainers unavailable: %v", stackErr)
	}
	return pgURL, rabbitURL
}

func migrationsDir(t *testing.T) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	return "file://" + filepath.Join(filepath.Dir(file), "..", "..", "internal", "infrastructure", "postgres", "migrations")
}

func setMigrations(t *testing.T, url string) {
	t.Helper()
	old := migrationsURL
	migrationsURL = url
	t.Cleanup(func() { migrationsURL = old })
}

// testHTTPPort is the HTTP_PORT value tests use to ask for a kernel-assigned port: a valid port,
// because configuration never admits 0, that the bind turns into port 0 (porttest.Rewrite).
const testHTTPPort = porttest.Sentinel

// kernelAssignedPort wraps the HTTP bind so the address ":"+testHTTPPort binds port 0.
func kernelAssignedPort(listen func(network, addr string) (net.Listener, error)) func(network, addr string) (net.Listener, error) {
	return func(network, addr string) (net.Listener, error) {
		return listen(network, porttest.Rewrite(addr))
	}
}

// boundHTTPPort makes the next run report the port its HTTP server bound; the kernel assigns it
// at the one bind the service performs. The returned func waits for that port.
func boundHTTPPort(t *testing.T) func() string {
	t.Helper()
	bound := porttest.NewBound()
	old := listenHTTP
	listenHTTP = func(network, addr string) (net.Listener, error) {
		ln, err := old(network, addr)
		if err == nil {
			bound.Record(ln.Addr().String())
		}
		return ln, err
	}
	t.Cleanup(func() { listenHTTP = old })
	return func() string { t.Helper(); return bound.Wait(t, "HTTP server") }
}

func TestRunMigrations(t *testing.T) {
	pg, _ := stack(t)

	t.Run("applies the migrations and is idempotent", func(t *testing.T) {
		setMigrations(t, migrationsDir(t))
		assert.NoError(t, runMigrations(pg))
		assert.NoError(t, runMigrations(pg), "a second run has no change to apply")
	})

	t.Run("missing migrations directory", func(t *testing.T) {
		setMigrations(t, "file://"+filepath.Join(t.TempDir(), "does-not-exist"))
		assert.Error(t, runMigrations(pg))
	})

	t.Run("invalid migration SQL", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "1_broken.up.sql"), []byte("THIS IS NOT SQL;"), 0o600))
		setMigrations(t, "file://"+dir)
		// Use a database of its own so the broken migration cannot disturb others.
		assert.Error(t, runMigrations(pg+"&x-migrations-table=broken_migrations"))
	})
}

func TestDialDB(t *testing.T) {
	pg, _ := stack(t)

	t.Setenv("DB_MAX_OPEN_CONNS", "7")
	db, err := dialDB(pg)
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	assert.Equal(t, 7, sqlDB.Stats().MaxOpenConnections)
	assert.NoError(t, sqlDB.Ping())
	_ = sqlDB.Close()

	_, err = dialDB("postgres://nobody:nothing@127.0.0.1:1/none?sslmode=disable")
	assert.Error(t, err)
}

func TestNewPublisherAndListener(t *testing.T) {
	_, url := stack(t)
	mgr := newRabbitConn(url)
	require.NoError(t, mgr.Connect())
	defer func() { _ = mgr.Close() }()

	pub, err := newPublisher(url)
	require.NoError(t, err)
	assert.NoError(t, pub.Close())

	l, err := newListener(mgr, true)
	require.NoError(t, err)
	assert.NotNil(t, l)
}

// The whole service wired with the production constructors: it migrates the
// database, creates the RabbitMQ topology, serves /health and /metrics, and
// stops cleanly when the context ends.
func TestRun_FullStack(t *testing.T) {
	pg, url := stack(t)
	setMigrations(t, migrationsDir(t))
	httpPort := boundHTTPPort(t)
	t.Setenv("POSTGRES_URL", pg)
	t.Setenv("RABBITMQ_URL", url)
	t.Setenv("HTTP_PORT", testHTTPPort)
	t.Setenv("RABBITMQ_AUTO_DECLARE", "true")

	var rpc *rabbitmq.RPCClient
	oldNew := newRPCClient
	newRPCClient = func(u string, opts ...rabbitmq.RPCClientOption) (*rabbitmq.RPCClient, error) {
		c, err := oldNew(u, opts...)
		rpc = c
		return c, err
	}
	defer func() { newRPCClient = oldNew }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, devEnvOS, dialDB, newRabbitConn, runMigrations, newPublisher, newListener,
			slog.New(slog.NewTextHandler(os.Stderr, nil)))
	}()
	port := httpPort()

	require.Eventually(t, func() bool {
		resp, err := http.Get("http://127.0.0.1:" + port + "/health")
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		return resp.StatusCode == http.StatusOK
	}, 30*time.Second, 200*time.Millisecond, "/health must report UP once db and rabbitmq are connected")

	resp, err := http.Get("http://127.0.0.1:" + port + "/metrics")
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(20 * time.Second):
		t.Fatal("run did not stop after the context was cancelled")
	}
	require.NotNil(t, rpc)
	select {
	case <-rpc.Done():
	default:
		t.Fatal("the party RPC client was not closed on shutdown")
	}
}

func mockDeps() (func(string) (*gorm.DB, error), func(string) rmqConnManager, func(string) error, func(string) (rabbitmq.Publisher, error)) {
	return func(string) (*gorm.DB, error) { return &gorm.DB{}, nil },
		func(string) rmqConnManager { return &mockConnManager{} },
		func(string) error { return nil },
		func(string) (rabbitmq.Publisher, error) { return &mockPublisher{}, nil }
}

// A listener that cannot start while the broker connection is healthy (here: the connection it
// was built on is already closed) is a real failure, not a connection loss: it takes the whole
// service down instead of leaving a deaf process running.
func TestRun_ListenerStartFailureStopsService(t *testing.T) {
	withoutPruner(t)
	_, url := stack(t)
	conn, err := amqp.Dial(url)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	t.Setenv("HTTP_PORT", testHTTPPort)
	t.Setenv("RABBITMQ_URL", url)
	dial, _, migrate, pub := mockDeps()

	done := make(chan error, 1)
	go func() {
		done <- run(context.Background(), devEnvOS, dial, newRabbitConn, migrate, pub,
			func(rmqConnManager, bool) (*rabbitTransport.Listener, error) {
				return rabbitTransport.NewListener(conn, false)
			}, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	}()

	select {
	case err := <-done:
		// The error is returned so main logs it and exits non-zero (the orchestrator
		// then restarts the process).
		require.Error(t, err)
		assert.Contains(t, err.Error(), "listener stopped")
	case <-time.After(15 * time.Second):
		t.Fatal("service kept running after the listener failed")
	}
}

// fakeConnManager is an rmqConnManager whose connection and reconnect signal the test controls.
type fakeConnManager struct {
	mockConnManager
	mu     sync.Mutex
	conn   *amqp.Connection
	notify chan struct{}
}

func (f *fakeConnManager) GetConnection() *amqp.Connection {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.conn
}

func (f *fakeConnManager) setConn(c *amqp.Connection) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.conn = c
}

func (f *fakeConnManager) ReconnectNotify() <-chan struct{} { return f.notify }

// deadListener is a listener whose Start fails at once (its connection is closed).
func deadListener(t *testing.T, url string) *rabbitTransport.Listener {
	t.Helper()
	conn, err := amqp.Dial(url)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	l, err := rabbitTransport.NewListener(conn, true)
	require.NoError(t, err)
	return l
}

func superviseAsync(ctx context.Context, mgr rmqConnManager, l *rabbitTransport.Listener,
	newL func(rmqConnManager, bool) (*rabbitTransport.Listener, error)) <-chan error {
	done := make(chan error, 1)
	go func() {
		done <- superviseListener(ctx, mgr, l, true, nil, newL, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	}()
	return done
}

// After a connection loss the supervisor waits, wakes on the reconnect notification and rebuilds
// the listener on the new connection; a rebuild failure is returned.
func TestSuperviseListener_RebuildsAfterReconnectNotification(t *testing.T) {
	_, url := stack(t)
	live, err := amqp.Dial(url)
	require.NoError(t, err)
	defer func() { _ = live.Close() }()
	mgr := &fakeConnManager{notify: make(chan struct{}, 1)} // no connection: lost

	rebuilt := make(chan struct{})
	done := superviseAsync(context.Background(), mgr, deadListener(t, url),
		func(m rmqConnManager, _ bool) (*rabbitTransport.Listener, error) {
			assert.Same(t, live, m.GetConnection(), "the rebuilt listener must use the reconnected connection")
			close(rebuilt)
			return nil, errors.New("boom")
		})

	select {
	case <-rebuilt:
		t.Fatal("listener rebuilt before the connection was back")
	case err := <-done:
		t.Fatalf("supervisor returned while the connection was lost: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	mgr.setConn(live)
	mgr.notify <- struct{}{}

	select {
	case err := <-done:
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to rebuild listener after reconnect")
	case <-time.After(15 * time.Second):
		t.Fatal("supervisor did not rebuild the listener")
	}
}

// A missed (non-blocking) reconnect notification does not strand the supervisor: it re-checks the
// connection on a timer. A closed connection counts as lost, too.
func TestSuperviseListener_PollsWhenNotificationIsMissed(t *testing.T) {
	_, url := stack(t)
	old := listenerRetryInterval
	listenerRetryInterval = 10 * time.Millisecond
	defer func() { listenerRetryInterval = old }()

	closed, err := amqp.Dial(url)
	require.NoError(t, err)
	require.NoError(t, closed.Close())
	live, err := amqp.Dial(url)
	require.NoError(t, err)
	defer func() { _ = live.Close() }()
	mgr := &fakeConnManager{conn: closed} // never notifies (nil channel)

	rebuilt := make(chan struct{})
	done := superviseAsync(context.Background(), mgr, deadListener(t, url),
		func(rmqConnManager, bool) (*rabbitTransport.Listener, error) {
			close(rebuilt)
			return nil, errors.New("boom")
		})

	select {
	case <-rebuilt:
		t.Fatal("listener rebuilt while the connection was still closed")
	case <-time.After(100 * time.Millisecond):
	}
	mgr.setConn(live)
	select {
	case <-rebuilt:
	case <-time.After(15 * time.Second):
		t.Fatal("supervisor did not notice the restored connection")
	}
	require.Error(t, <-done)
}

// Shutdown while waiting for a reconnect ends the supervisor without an error.
func TestSuperviseListener_StopsWhenContextEndsWhileWaiting(t *testing.T) {
	_, url := stack(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := superviseAsync(ctx, &fakeConnManager{}, deadListener(t, url),
		func(rmqConnManager, bool) (*rabbitTransport.Listener, error) {
			t.Error("must not rebuild after shutdown")
			return nil, nil
		})

	select {
	case err := <-done:
		t.Fatalf("supervisor returned early: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(15 * time.Second):
		t.Fatal("supervisor did not stop on shutdown")
	}
}

// stubListener is a listenerStarter whose Start returns what the test wants.
type stubListener struct{ err error }

func (s stubListener) Start(context.Context, *rabbitTransport.Handlers) error { return s.err }

// Start returning nil while the context is live would leave the service running with no
// consumer: it is reported as an error instead, whether or not the connection is healthy.
func TestSuperviseListener_UnexpectedNilReturnIsAnError(t *testing.T) {
	_, url := stack(t)
	live, err := amqp.Dial(url)
	require.NoError(t, err)
	defer func() { _ = live.Close() }()
	closed, err := amqp.Dial(url)
	require.NoError(t, err)
	require.NoError(t, closed.Close())

	for name, conn := range map[string]*amqp.Connection{"healthy connection": live, "lost connection": closed} {
		t.Run(name, func(t *testing.T) {
			mgr := &fakeConnManager{conn: conn}
			err := superviseListener(context.Background(), mgr, stubListener{}, true, nil,
				func(rmqConnManager, bool) (*rabbitTransport.Listener, error) {
					t.Error("must not rebuild after an unexpected nil return")
					return nil, nil
				}, slog.New(slog.NewTextHandler(os.Stderr, nil)))
			require.ErrorIs(t, err, errListenerStopped)
		})
	}
}

// A nil return after shutdown began is the normal stop, not an error.
func TestSuperviseListener_NilReturnAfterShutdownIsNotAnError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.NoError(t, superviseListener(ctx, &fakeConnManager{}, stubListener{}, true, nil, nil,
		slog.New(slog.NewTextHandler(os.Stderr, nil))))
}

// brokerConnectionNames lists the connection_name of every connection on the test broker.
func brokerConnectionNames(t *testing.T) []string {
	t.Helper()
	base, err := rmqC.PortEndpoint(context.Background(), "15672/tcp", "http")
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodGet, base+"/api/connections", nil)
	require.NoError(t, err)
	req.SetBasicAuth("guest", "guest")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	var conns []struct {
		Props map[string]any `json:"client_properties"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&conns))
	var names []string
	for _, c := range conns {
		if n, ok := c.Props["connection_name"].(string); ok {
			names = append(names, n)
		}
	}
	return names
}

// killBrokerConnections makes the broker drop every client connection (a broker restart as the
// service sees it).
func killBrokerConnections(t *testing.T) {
	t.Helper()
	code, _, err := rmqC.Exec(context.Background(), []string{"rabbitmqctl", "close_all_connections", "test"})
	require.NoError(t, err)
	require.Equal(t, 0, code)
}

// The production failure: the broker drops the service's connections while it runs. The service
// must keep working afterwards, not just stay up: it consumes commands again (the listener was
// rebuilt on the reconnected connection) and publishes events again (the publisher redialled).
func TestRun_ResumesPublishingAndConsumingAfterBrokerConnectionLoss(t *testing.T) {
	pg, url := stack(t)
	setMigrations(t, migrationsDir(t))
	httpPort := boundHTTPPort(t)
	t.Setenv("POSTGRES_URL", pg)
	t.Setenv("RABBITMQ_URL", url)
	t.Setenv("HTTP_PORT", testHTTPPort)
	t.Setenv("RABBITMQ_AUTO_DECLARE", "true")
	old := listenerRetryInterval
	listenerRetryInterval = 100 * time.Millisecond
	defer func() { listenerRetryInterval = old }()

	var rpc *rabbitmq.RPCClient
	oldNew := newRPCClient
	newRPCClient = func(u string, opts ...rabbitmq.RPCClientOption) (*rabbitmq.RPCClient, error) {
		c, err := oldNew(u, opts...)
		rpc = c
		return c, err
	}
	defer func() { newRPCClient = oldNew }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, devEnvOS, dialDB, newRabbitConn, runMigrations, newPublisher, newListener,
			slog.New(slog.NewTextHandler(os.Stderr, nil)))
	}()
	port := httpPort()

	healthy := func() bool {
		resp, err := http.Get("http://127.0.0.1:" + port + "/health")
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		return resp.StatusCode == http.StatusOK
	}
	require.Eventually(t, healthy, 30*time.Second, 100*time.Millisecond)

	// roundTrip creates a party through the command queue (consume) and waits for the
	// evt.party.created event the outbox worker publishes for it (publish).
	roundTrip := func(id string) {
		t.Helper()
		var conn *amqp.Connection
		require.Eventually(t, func() bool {
			var err error
			conn, err = amqp.Dial(url)
			return err == nil
		}, 30*time.Second, 100*time.Millisecond)
		defer func() { _ = conn.Close() }()
		ch, err := conn.Channel()
		require.NoError(t, err)
		require.NoError(t, ch.ExchangeDeclare(rabbitTransport.EventExchange, "topic", true, false, false, false, nil))
		q, err := ch.QueueDeclare("", false, true, true, false, nil)
		require.NoError(t, err)
		require.NoError(t, ch.QueueBind(q.Name, rabbitTransport.EvtPartyCreated, rabbitTransport.EventExchange, false, nil))
		events, err := ch.Consume(q.Name, "", true, true, false, false, nil)
		require.NoError(t, err)

		// The command queue is durable: a command published while the listener is being
		// rebuilt waits there for the new consumer.
		require.NoError(t, ch.PublishWithContext(context.Background(), rabbitTransport.CommandExchange,
			rabbitTransport.CmdPartyCreate, false, false, amqp.Publishing{
				ContentType: "application/json",
				Headers:     amqp.Table{"Authorization": "Bearer test-token", "user": "tester"},
				Body:        []byte(`{"@type":"Individual","id":"` + id + `","givenName":"Re","familyName":"Connect"}`),
			}))
		deadline := time.After(60 * time.Second)
		for {
			select {
			case d := <-events:
				if strings.Contains(string(d.Body), id) {
					return
				}
			case <-deadline:
				t.Fatalf("no evt.party.created for %q: the service did not consume the command or publish the event", id)
			}
		}
	}

	// The service's three connections are distinguishable in the broker UI.
	require.Eventually(t, func() bool {
		names := brokerConnectionNames(t)
		return slices.Contains(names, managerConnectionName) &&
			slices.Contains(names, publisherConnectionName) &&
			slices.Contains(names, rpcConnectionName)
	}, 20*time.Second, 200*time.Millisecond, "connection names in the broker UI")

	// Unique ids: the database outlives -count=N repetitions of this test.
	run := time.Now().UnixNano()
	roundTrip(fmt.Sprintf("before-loss-%d", run))

	killBrokerConnections(t)
	roundTrip(fmt.Sprintf("after-loss-%d", run))
	require.Eventually(t, healthy, 30*time.Second, 100*time.Millisecond, "/health must be UP again after the reconnect")

	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("run did not stop after the context was cancelled")
	}
	require.NotNil(t, rpc)
}

// If the HTTP port is taken the service stops with an error (so the process exits
// non-zero and is restarted) rather than running without its health endpoint.
func TestRun_HTTPServerFailureStopsService(t *testing.T) {
	withoutPruner(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	t.Setenv("HTTP_PORT", port)
	dial, rabbit, migrate, pub := mockDeps()

	done := make(chan error, 1)
	go func() {
		done <- run(context.Background(), devEnvOS, dial, rabbit, migrate, pub,
			func(rmqConnManager, bool) (*rabbitTransport.Listener, error) { return nil, nil },
			slog.New(slog.NewTextHandler(os.Stderr, nil)))
	}()

	select {
	case err := <-done:
		require.Error(t, err)
		assert.Contains(t, err.Error(), "http server failed")
	case <-time.After(15 * time.Second):
		t.Fatal("service kept running after the HTTP server failed")
	}
}

// A request still in flight when shutdown starts outlives the 5s grace period:
// the failure to drain is logged and the service still stops.
func TestRun_ShutdownTimesOutOnStuckConnection(t *testing.T) {
	withoutPruner(t)
	httpPort := boundHTTPPort(t)
	t.Setenv("HTTP_PORT", testHTTPPort)
	dial, rabbit, migrate, pub := mockDeps()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, devEnvOS, dial, rabbit, migrate, pub,
			func(rmqConnManager, bool) (*rabbitTransport.Listener, error) { return nil, nil },
			slog.New(slog.NewTextHandler(os.Stderr, nil)))
	}()
	port := httpPort()

	// An unfinished request keeps the connection active.
	var conn net.Conn
	require.Eventually(t, func() bool {
		var err error
		conn, err = net.Dial("tcp", "127.0.0.1:"+port)
		return err == nil
	}, 10*time.Second, 50*time.Millisecond)
	defer func() { _ = conn.Close() }()
	// The headers are complete but the promised body never arrives, so the server marks the
	// connection active and keeps it so. A request with unfinished headers would leave it in
	// StateNew, which Shutdown treats as idle once it is over 5s old (compared at whole-second
	// resolution): on a slow run it would close it and return nil, so the "forced to shutdown"
	// branch would be covered only some of the time.
	_, err := conn.Write([]byte("POST /health HTTP/1.1\r\nHost: localhost\r\nContent-Length: 10\r\n\r\n"))
	require.NoError(t, err)
	time.Sleep(200 * time.Millisecond)

	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(20 * time.Second):
		t.Fatal("run did not stop")
	}
}

func TestMainFunc_ExitsWithStatus1WhenServiceFails(t *testing.T) {
	t.Setenv("POSTGRES_URL", "postgres://nobody:nothing@127.0.0.1:1/none?sslmode=disable")
	var code []int
	oldExit := exitFn
	exitFn = func(c int) { code = append(code, c) }
	defer func() { exitFn = oldExit }()

	main()

	assert.Equal(t, []int{1}, code)
}

func TestMainFunc_ContinuesWithoutTracing(t *testing.T) {
	t.Setenv("POSTGRES_URL", "postgres://nobody:nothing@127.0.0.1:1/none?sslmode=disable")
	oldExit, oldTracer := exitFn, initTracerFn
	exitFn = func(int) {}
	initTracerFn = func(string) (func(context.Context) error, error) { return nil, errors.New("no collector") }
	defer func() { exitFn, initTracerFn = oldExit, oldTracer }()

	// A tracer failure is logged, not fatal: the service still tries to start (and
	// here fails on the unreachable database, which proves it got that far).
	assert.NotPanics(t, main)
}

// A party an earlier release soft-deleted is erased when the service starts: the real sweep, wired as
// main.go wires it, on a real database; the log line names counts, never a party.
func TestRun_StartUpSweepErasesSoftDeletedParties(t *testing.T) {
	pg, url := stack(t)
	setMigrations(t, migrationsDir(t))
	require.NoError(t, runMigrations(pg))
	db, err := dialDB(pg)
	require.NoError(t, err)
	const id = "5a5a5a5a-0000-4000-8000-000000000001"
	require.NoError(t, db.Exec(`DELETE FROM erased_customers`).Error)
	require.NoError(t, db.Exec(`DELETE FROM parties WHERE id = ?`, id).Error)
	require.NoError(t, db.Exec(`INSERT INTO parties (id, type, status) VALUES (?, 'Individual', 'Deleted')`, id).Error)
	require.NoError(t, db.Exec(`INSERT INTO individuals (id, given_name) VALUES (?, 'Zorqon')`, id).Error)

	old := sweepSoftDeleted
	sweepSoftDeleted = productionSweep
	t.Cleanup(func() { sweepSoftDeleted = old })
	t.Setenv("POSTGRES_URL", pg)
	t.Setenv("RABBITMQ_URL", url)
	t.Setenv("HTTP_PORT", testHTTPPort)
	t.Setenv("RABBITMQ_AUTO_DECLARE", "true")
	var logs syncBuffer
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, devEnvOS, dialDB, newRabbitConn, runMigrations, newPublisher, newListener,
			slog.New(slog.NewTextHandler(&logs, nil)))
	}()

	require.Eventually(t, func() bool {
		select {
		case err := <-done:
			t.Fatalf("run stopped early: %v\n%s", err, logs.String())
		default:
		}
		var n int64
		_ = db.Raw(`SELECT count(*) FROM parties WHERE id = ?`, id).Scan(&n).Error
		return n == 0
	}, 30*time.Second, 100*time.Millisecond, "the soft-deleted party is erased at start")
	require.Eventually(t, func() bool { return strings.Contains(logs.String(), "soft-deleted parties erased") }, 10*time.Second, 50*time.Millisecond)
	assert.NotContains(t, logs.String(), id)
	var n int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM individuals WHERE id = ?`, id).Scan(&n).Error)
	assert.Zero(t, n)
	require.NoError(t, db.Raw(`SELECT count(*) FROM erased_customers`).Scan(&n).Error)
	assert.EqualValues(t, 1, n)

	cancel()
	require.NoError(t, <-done)
}

type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
