package main

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	rabbitContainer "github.com/testcontainers/testcontainers-go/modules/rabbitmq"
	"github.com/testcontainers/testcontainers-go/wait"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/rabbitmq"
	transportRabbit "tmf/services/customer-management/internal/transport/rabbitmq"
)

var (
	pgURL     string // admin connection string of the shared Postgres container
	rabbitURL string
)

func TestMain(m *testing.M) {
	ctx := context.Background()

	pg, err := postgres.Run(ctx, "postgres:15",
		postgres.WithDatabase("testdb"), postgres.WithUsername("postgres"), postgres.WithPassword("password"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).WithStartupTimeout(60*time.Second)))
	if err != nil {
		log.Fatalf("failed to start postgres: %v", err)
	}
	rabbit, err := rabbitContainer.Run(ctx, "rabbitmq:3-management",
		testcontainers.WithWaitStrategy(wait.ForLog("Server startup complete").WithStartupTimeout(60*time.Second)))
	if err != nil {
		_ = pg.Terminate(ctx)
		log.Fatalf("failed to start rabbitmq: %v", err)
	}

	code := 1
	func() {
		if pgURL, err = pg.ConnectionString(ctx, "sslmode=disable"); err != nil {
			log.Printf("postgres url: %v", err)
			return
		}
		if rabbitURL, err = rabbit.AmqpURL(ctx); err != nil {
			log.Printf("rabbitmq url: %v", err)
			return
		}
		if err = declareListenerTopology(rabbitURL); err != nil {
			log.Printf("rabbitmq topology: %v", err)
			return
		}
		code = m.Run()
	}()

	_ = rabbit.Terminate(ctx)
	_ = pg.Terminate(ctx)
	os.Exit(code)
}

// declareListenerTopology creates what production provisions externally (the listener only
// passively declares its queues).
func declareListenerTopology(url string) error {
	conn, err := amqp.Dial(url)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	if err != nil {
		return err
	}
	for name, kind := range map[string]string{
		transportRabbit.EventExchange: "topic", transportRabbit.CommandExchange: "topic", transportRabbit.DeadLetterExchange: "fanout",
	} {
		if err := ch.ExchangeDeclare(name, kind, true, false, false, false, nil); err != nil {
			return err
		}
	}
	for _, q := range []string{transportRabbit.DeadLetterQueue, transportRabbit.CustomerQueue, transportRabbit.EventQueue} {
		if _, err := ch.QueueDeclare(q, true, false, false, false, nil); err != nil {
			return err
		}
	}
	return nil
}

// newDatabase creates an empty database in the shared Postgres container and returns its URL.
func newDatabase(t *testing.T) string {
	t.Helper()
	admin, err := gorm.Open(gormPostgres.Open(pgURL), &gorm.Config{})
	require.NoError(t, err)
	sqlAdmin, err := admin.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlAdmin.Close() })

	name := fmt.Sprintf("db_%d", time.Now().UnixNano())
	require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
	t.Cleanup(func() { _ = admin.Exec("DROP DATABASE " + name + " WITH (FORCE)").Error })
	return strings.Replace(pgURL, "/testdb?", "/"+name+"?", 1)
}

func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	return fmt.Sprintf("%d", l.Addr().(*net.TCPAddr).Port)
}

func waitHealthy(t *testing.T, port string) {
	t.Helper()
	require.Eventually(t, func() bool {
		resp, err := http.Get("http://127.0.0.1:" + port + "/health")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 30*time.Second, 100*time.Millisecond)
}

func TestRunMigrations(t *testing.T) {
	url := newDatabase(t)

	require.NoError(t, runMigrations(url), "first run applies every migration")
	require.NoError(t, runMigrations(url), "second run has nothing to do")

	db, err := gorm.Open(gormPostgres.Open(url), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, _ := db.DB()
	t.Cleanup(func() { _ = sqlDB.Close() })
	// Rewind the recorded version so migration 2 runs again over tables that already exist.
	require.NoError(t, db.Exec("UPDATE schema_migrations SET version = 1").Error)
	err = runMigrations(url)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to run migrations")
}

// main wired to real Postgres and RabbitMQ: starts, serves /health and shuts down on SIGTERM.
func TestMain_StartsAndStopsOnSigterm(t *testing.T) {
	port := freePort(t)
	t.Setenv("POSTGRES_URL", newDatabase(t))
	t.Setenv("RABBITMQ_URL", rabbitURL)
	t.Setenv("HTTP_PORT", port)

	oldExit := osExit
	t.Cleanup(func() { osExit = oldExit })
	exitCode := -1
	osExit = func(code int) { exitCode = code }

	done := make(chan struct{})
	go func() {
		main()
		close(done)
	}()

	waitHealthy(t, port) // the signal handler is installed before the server starts
	require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM))

	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("main did not return after SIGTERM")
	}
	assert.Equal(t, -1, exitCode, "a clean shutdown must not call os.Exit")
}

// realDeps returns run() dependencies backed by the containers, each overridable.
type deps struct {
	env       map[string]string
	dbDial    func(string) (*gorm.DB, error)
	rabbit    func(string) (*amqp.Connection, error)
	publisher func(*amqp.Connection) (rabbitmq.Publisher, error)
	listener  func(*amqp.Connection) (*transportRabbit.Listener, error)
	consumer  func(*amqp.Connection) (rabbitmq.Consumer, error)
}

func newDeps(t *testing.T) *deps {
	d := &deps{
		env: map[string]string{"POSTGRES_URL": newDatabase(t), "RABBITMQ_URL": rabbitURL, "HTTP_PORT": freePort(t)},
		dbDial: func(dsn string) (*gorm.DB, error) {
			return gorm.Open(gormPostgres.Open(dsn), &gorm.Config{})
		},
		rabbit:    amqp.Dial,
		publisher: func(*amqp.Connection) (rabbitmq.Publisher, error) { return &mockPublisher{}, nil },
		listener:  transportRabbit.NewListener,
		consumer:  func(*amqp.Connection) (rabbitmq.Consumer, error) { return &mockConsumer{}, nil },
	}
	return d
}

func (d *deps) run(ctx context.Context) error {
	return run(ctx,
		func(k, f string) string {
			if v, ok := d.env[k]; ok {
				return v
			}
			return f
		},
		d.dbDial, d.rabbit, runMigrations, d.publisher, d.listener, d.consumer,
		slog.New(slog.NewTextHandler(os.Stdout, nil)))
}

func closedConn(t *testing.T) *amqp.Connection {
	conn, err := amqp.Dial(rabbitURL)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	return conn
}

func TestRun_TelemetryFailuresAreNotFatal(t *testing.T) {
	old := initTracer
	t.Cleanup(func() { initTracer = old })

	for name, fn := range map[string]func(string) (func(context.Context) error, error){
		"init fails": func(string) (func(context.Context) error, error) { return nil, fmt.Errorf("no collector") },
		"shutdown fails": func(string) (func(context.Context) error, error) {
			return func(context.Context) error { return fmt.Errorf("flush failed") }, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			initTracer = fn
			d := newDeps(t)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			assert.NoError(t, d.run(ctx))
		})
	}
}

func TestRun_CleanupFailuresAreLoggedNotReturned(t *testing.T) {
	d := newDeps(t)
	d.rabbit = func(string) (*amqp.Connection, error) { return closedConn(t), nil } // Close() will fail
	d.publisher = func(*amqp.Connection) (rabbitmq.Publisher, error) {
		return &mockPublisher{closeErr: fmt.Errorf("publisher close failed")}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	assert.NoError(t, d.run(ctx))
}

func TestRun_BindRPCHandlersError(t *testing.T) {
	d := newDeps(t)
	d.consumer = func(*amqp.Connection) (rabbitmq.Consumer, error) {
		return &mockConsumer{subscribeErr: fmt.Errorf("cannot subscribe")}, nil
	}
	err := d.run(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to bind RPC handlers")
}

// A listener that cannot start (its connection is gone) must not take the process down
// silently: it is logged and the workers are cancelled, and run still shuts down cleanly.
func TestRun_ListenerStartFailureIsLogged(t *testing.T) {
	d := newDeps(t)
	d.rabbit = func(string) (*amqp.Connection, error) { return closedConn(t), nil }
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	assert.NoError(t, d.run(ctx))
}

func TestRun_HealthServerCannotListen(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = busy.Close() })

	d := newDeps(t)
	d.env["HTTP_PORT"] = fmt.Sprintf("%d", busy.Addr().(*net.TCPAddr).Port)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	assert.NoError(t, d.run(ctx))
}

// A client holding a request open keeps the health server from draining; run reports it
// and still returns once the 5s shutdown deadline passes.
func TestRun_ShutdownDeadlineExceededWithStuckClient(t *testing.T) {
	d := newDeps(t)
	port := d.env["HTTP_PORT"]
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- d.run(ctx) }()
	waitHealthy(t, port)

	conn, err := net.Dial("tcp", "127.0.0.1:"+port)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = conn.Write([]byte("GET /health HTTP/1.1\r\nHost: x\r\n")) // headers never finished
	require.NoError(t, err)
	time.Sleep(200 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("run did not return")
	}
}
