package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	tcrabbitmq "github.com/testcontainers/testcontainers-go/modules/rabbitmq"
	"github.com/testcontainers/testcontainers-go/wait"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/rabbitmq"
)

var (
	pgURL   string
	amqpURL string
)

// TestMain starts one Postgres and one RabbitMQ container for the whole package and always
// terminates them, even when a test fails.
func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

func runTests(m *testing.M) int {
	ctx := context.Background()

	pg, err := tcpostgres.Run(ctx,
		"postgres:15",
		tcpostgres.WithDatabase("testdb"),
		tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword("password"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(60*time.Second)),
	)
	if pg != nil {
		defer func() { _ = pg.Terminate(ctx) }()
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to start postgres: %v\n", err)
		return 1
	}
	pgURL, err = pg.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to get postgres connection string: %v\n", err)
		return 1
	}

	rmq, err := tcrabbitmq.Run(ctx,
		"rabbitmq:3.12-management",
		tcrabbitmq.WithAdminPassword("guest"),
		tcrabbitmq.WithAdminUsername("guest"),
	)
	if rmq != nil {
		defer func() { _ = rmq.Terminate(ctx) }()
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to start rabbitmq: %v\n", err)
		return 1
	}
	amqpURL, err = rmq.AmqpURL(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to get amqp url: %v\n", err)
		return 1
	}
	return m.Run()
}

// syncBuffer is a goroutine-safe log sink the tests can poll.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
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

// useInfra points the service at the shared containers and restores every seam afterwards.
func useInfra(t *testing.T) {
	t.Helper()
	t.Setenv("POSTGRES_URL", pgURL)
	t.Setenv("RABBITMQ_URL", amqpURL)

	migrations, err := filepath.Abs("../../internal/adapter/repository/migrations")
	require.NoError(t, err)

	origDial, origDelay, origMig := dialRabbit, rabbitRetryDelay, migrationsSource
	origPub, origCons, origExit := newSharedPublisher, newConsumerFunc, exit
	t.Cleanup(func() {
		dialRabbit, rabbitRetryDelay, migrationsSource = origDial, origDelay, origMig
		newSharedPublisher, newConsumerFunc, exit = origPub, origCons, origExit
	})
	migrationsSource = "file://" + migrations
	rabbitRetryDelay = time.Millisecond
}

func newLogger() (*slog.Logger, *syncBuffer) {
	buf := &syncBuffer{}
	return slog.New(slog.NewTextHandler(buf, nil)), buf
}

// failingSubscribeConsumer wraps a real consumer and rejects every Subscribe.
type failingSubscribeConsumer struct{ rabbitmq.Consumer }

func (failingSubscribeConsumer) Subscribe(string, rabbitmq.ConsumerHandler) error {
	return errors.New("subscribe refused")
}

func TestRun_StartsServesAndShutsDownOnContextCancel(t *testing.T) {
	useInfra(t)
	logger, logs := newLogger()

	// The first dial fails, so the retry loop must back off and dial again.
	var conn *amqp.Connection
	dials := 0
	dialRabbit = func(url string) (*amqp.Connection, error) {
		dials++
		if dials == 1 {
			return nil, errors.New("broker not ready")
		}
		c, err := amqp.Dial(url)
		conn = c
		return c, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, logger) }()

	require.Eventually(t, func() bool {
		return strings.Contains(logs.String(), "Product Catalog Management Service Started")
	}, 60*time.Second, 100*time.Millisecond, "service did not start; logs:\n%s", logs.String())
	assert.Equal(t, 2, dials)
	assert.Contains(t, logs.String(), "Failed to connect to RabbitMQ, retrying")
	assert.Contains(t, logs.String(), "Database migrations applied successfully")

	// The service really consumes: the RPC queue exists on the broker.
	probe, err := amqp.Dial(amqpURL)
	require.NoError(t, err)
	defer func() { _ = probe.Close() }()
	ch, err := probe.Channel()
	require.NoError(t, err)
	_, err = ch.QueueDeclarePassive("catalog_rpc_queue", true, false, false, false, nil)
	assert.NoError(t, err)

	// Closing the connection early makes the deferred close report an error, which is logged.
	require.NoError(t, conn.Close())
	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("run did not return after context cancel")
	}
	assert.Contains(t, logs.String(), "Shutting down...")
	assert.Contains(t, logs.String(), "Error closing RabbitMQ connection")
}

func TestRun_StartupFailures(t *testing.T) {
	badMigrations := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(badMigrations, "1_broken.up.sql"), []byte("THIS IS NOT SQL;"), 0o600))

	tests := []struct {
		name    string
		setup   func(t *testing.T)
		wantErr string
	}{
		{
			name: "database unreachable",
			setup: func(t *testing.T) {
				t.Setenv("POSTGRES_URL", "host=127.0.0.1 port=1 user=x password=x dbname=x sslmode=disable connect_timeout=2")
			},
			wantErr: "failed to connect to database",
		},
		{
			name:    "migrations source missing",
			setup:   func(*testing.T) { migrationsSource = "file:///does/not/exist" },
			wantErr: "failed to initialize migrations",
		},
		{
			name: "migration statement fails",
			setup: func(t *testing.T) {
				// A fresh database: the failing migration leaves schema_migrations dirty.
				admin, err := gorm.Open(postgres.Open(pgURL), &gorm.Config{})
				require.NoError(t, err)
				require.NoError(t, admin.Exec("CREATE DATABASE brokenmigrations").Error)
				t.Setenv("POSTGRES_URL", strings.Replace(pgURL, "/testdb", "/brokenmigrations", 1))
				migrationsSource = "file://" + badMigrations
			},
			wantErr: "failed to run migrations",
		},
		{
			name: "rabbitmq unreachable after retries",
			setup: func(*testing.T) {
				dialRabbit = func(string) (*amqp.Connection, error) { return nil, errors.New("connection refused") }
			},
			wantErr: "failed to connect to RabbitMQ after retries: connection refused",
		},
		{
			name: "shared publisher cannot be created",
			setup: func(*testing.T) {
				newSharedPublisher = func(*amqp.Connection) (rabbitmq.Publisher, error) {
					return nil, errors.New("no channel")
				}
			},
			wantErr: "failed to initialize shared rabbitmq publisher: no channel",
		},
		{
			name:    "command consumer cannot be created",
			setup:   failConsumerAt(1),
			wantErr: "failed to create command consumer",
		},
		{
			name:    "query consumer cannot be created",
			setup:   failConsumerAt(2),
			wantErr: "failed to create query consumer",
		},
		{
			name:    "rpc consumer cannot be created",
			setup:   failConsumerAt(3),
			wantErr: "failed to create RPC consumer",
		},
		{
			name:    "crud handlers cannot be bound",
			setup:   failSubscribeAt(1),
			wantErr: "failed to bind CRUD handlers: subscribe cmd.catalog.catalog.create: subscribe refused",
		},
		{
			name:    "rpc handlers cannot be bound",
			setup:   failSubscribeAt(3),
			wantErr: "failed to bind RPC handlers",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			useInfra(t)
			tc.setup(t)
			logger, _ := newLogger()

			err := run(context.Background(), logger)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

// failConsumerAt makes the nth newConsumerFunc call (1-based) fail.
func failConsumerAt(n int) func(*testing.T) {
	return func(*testing.T) {
		calls := 0
		real := newConsumerFunc
		newConsumerFunc = func(conn *amqp.Connection, exchange, queue string, opts ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error) {
			calls++
			if calls == n {
				return nil, errors.New("channel refused")
			}
			return real(conn, exchange, queue, opts...)
		}
	}
}

// failSubscribeAt makes the nth consumer (1-based) reject Subscribe.
func failSubscribeAt(n int) func(*testing.T) {
	return func(*testing.T) {
		calls := 0
		real := newConsumerFunc
		newConsumerFunc = func(conn *amqp.Connection, exchange, queue string, opts ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error) {
			calls++
			c, err := real(conn, exchange, queue, opts...)
			if err == nil && calls == n {
				return failingSubscribeConsumer{c}, nil
			}
			return c, err
		}
	}
}

func TestMain_ExitsWithStatusOneWhenStartupFails(t *testing.T) {
	useInfra(t)
	t.Setenv("POSTGRES_URL", "host=127.0.0.1 port=1 user=x password=x dbname=x sslmode=disable connect_timeout=2")
	code := -1
	exit = func(c int) { code = c }

	main()

	assert.Equal(t, 1, code)
}

func TestMain_ShutsDownOnSIGTERM(t *testing.T) {
	useInfra(t)
	exit = func(c int) { t.Errorf("unexpected exit(%d)", c) }

	done := make(chan struct{})
	go func() {
		main()
		close(done)
	}()

	// main installs its signal handler before dialing; keep signalling until it returns.
	deadline := time.After(90 * time.Second)
	tick := time.NewTicker(3 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return
		case <-tick.C:
			require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM))
		case <-deadline:
			t.Fatal("main did not shut down on SIGTERM")
		}
	}
}

func TestGetenvDefault(t *testing.T) {
	t.Setenv("PCM_TEST_SET", "value")
	t.Setenv("PCM_TEST_EMPTY", "")

	assert.Equal(t, "value", getenvDefault("PCM_TEST_SET", "fallback"))
	assert.Equal(t, "fallback", getenvDefault("PCM_TEST_EMPTY", "fallback"))
	assert.Equal(t, "fallback", getenvDefault("PCM_TEST_UNSET", "fallback"))
}
