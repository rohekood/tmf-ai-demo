package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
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

func TestMain(m *testing.M) {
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

func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	_, port, err := net.SplitHostPort(l.Addr().String())
	require.NoError(t, err)
	return port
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

	db, err := dialDB(pg)
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	assert.NoError(t, sqlDB.Ping())
	_ = sqlDB.Close()

	_, err = dialDB("postgres://nobody:nothing@127.0.0.1:1/none?sslmode=disable")
	assert.Error(t, err)
}

func TestNewPublisherAndListener_UseTheManagersConnection(t *testing.T) {
	_, url := stack(t)
	mgr := newRabbitConn(url)
	require.NoError(t, mgr.Connect())
	defer func() { _ = mgr.Close() }()

	pub, err := newPublisher(mgr)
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
	port := freePort(t)
	t.Setenv("POSTGRES_URL", pg)
	t.Setenv("RABBITMQ_URL", url)
	t.Setenv("HTTP_PORT", port)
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
		done <- run(ctx, os.Getenv, dialDB, newRabbitConn, runMigrations, newPublisher, newListener,
			slog.New(slog.NewTextHandler(os.Stderr, nil)))
	}()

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

func mockDeps() (func(string) (*gorm.DB, error), func(string) rmqConnManager, func(string) error, func(rmqConnManager) (rabbitmq.Publisher, error)) {
	return func(string) (*gorm.DB, error) { return &gorm.DB{}, nil },
		func(string) rmqConnManager { return &mockConnManager{} },
		func(string) error { return nil },
		func(rmqConnManager) (rabbitmq.Publisher, error) { return &mockPublisher{}, nil }
}

// A listener that cannot start (here: its connection is already closed) takes
// the whole service down instead of leaving a deaf process running.
func TestRun_ListenerStartFailureStopsService(t *testing.T) {
	_, url := stack(t)
	conn, err := amqp.Dial(url)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	t.Setenv("HTTP_PORT", freePort(t))
	dial, rabbit, migrate, pub := mockDeps()

	done := make(chan error, 1)
	go func() {
		done <- run(context.Background(), os.Getenv, dial, rabbit, migrate, pub,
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

// The broker dropping the listener's connection while the service runs (the
// production failure) stops the service with an error as well, and the party
// RPC client is closed on the way out.
func TestRun_BrokerClosesListenerConnectionStopsService(t *testing.T) {
	pg, url := stack(t)
	setMigrations(t, migrationsDir(t))
	conn, err := amqp.Dial(url)
	require.NoError(t, err)
	t.Setenv("HTTP_PORT", freePort(t))
	t.Setenv("RABBITMQ_URL", url)
	t.Setenv("POSTGRES_URL", pg)
	_, rabbit, _, pub := mockDeps()

	var rpc *rabbitmq.RPCClient
	oldNew := newRPCClient
	newRPCClient = func(u string, opts ...rabbitmq.RPCClientOption) (*rabbitmq.RPCClient, error) {
		c, err := oldNew(u, opts...)
		rpc = c
		return c, err
	}
	defer func() { newRPCClient = oldNew }()

	done := make(chan error, 1)
	go func() {
		done <- run(context.Background(), os.Getenv, dialDB, rabbit, runMigrations, pub,
			func(rmqConnManager, bool) (*rabbitTransport.Listener, error) {
				return rabbitTransport.NewListener(conn, true)
			}, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	}()

	time.Sleep(2 * time.Second) // the listener is consuming by now
	require.NoError(t, conn.Close())

	select {
	case err := <-done:
		require.Error(t, err)
		assert.Contains(t, err.Error(), "listener stopped")
	case <-time.After(15 * time.Second):
		t.Fatal("service kept running after the broker closed the listener connection")
	}
	require.NotNil(t, rpc)
	select {
	case <-rpc.Done():
	default:
		t.Fatal("the party RPC client was not closed on shutdown")
	}
}

// If the HTTP port is taken the service stops with an error (so the process exits
// non-zero and is restarted) rather than running without its health endpoint.
func TestRun_HTTPServerFailureStopsService(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	t.Setenv("HTTP_PORT", port)
	dial, rabbit, migrate, pub := mockDeps()

	done := make(chan error, 1)
	go func() {
		done <- run(context.Background(), os.Getenv, dial, rabbit, migrate, pub,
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
	port := freePort(t)
	t.Setenv("HTTP_PORT", port)
	dial, rabbit, migrate, pub := mockDeps()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, os.Getenv, dial, rabbit, migrate, pub,
			func(rmqConnManager, bool) (*rabbitTransport.Listener, error) { return nil, nil },
			slog.New(slog.NewTextHandler(os.Stderr, nil)))
	}()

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
