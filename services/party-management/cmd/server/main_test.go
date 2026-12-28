package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"gorm.io/gorm"

	"tmf/pkg/outbox"
	"tmf/pkg/rabbitmq"
	rabbitTransport "tmf/services/party-management/internal/transport/rabbitmq"
)

type mockPublisher struct{}

func (m *mockPublisher) DeclareTopicExchange(name string, durable, autoDelete, internal, noWait bool) error {
	return nil
}
func (m *mockPublisher) Publish(ctx context.Context, exchange, routingKey string, body any) error {
	return nil
}
func (m *mockPublisher) PublishToQueue(ctx context.Context, exchange, queue string, body any) error {
	return nil
}
func (m *mockPublisher) Close() error {
	return nil
}

type mockConnManager struct {
	connectErr error
}

func (m *mockConnManager) Connect() error                   { return m.connectErr }
func (m *mockConnManager) Close() error                     { return nil }
func (m *mockConnManager) GetConnection() *amqp.Connection  { return nil }
func (m *mockConnManager) ReconnectNotify() <-chan struct{} { return nil }

// withoutPruner replaces the outbox pruner with one that only waits for shutdown: the unit tests
// run on a database handle that is not connected, which a real pruner would query at once.
func withoutPruner(t *testing.T) {
	t.Helper()
	old := runOutboxPruner
	runOutboxPruner = func(ctx context.Context, _ *outbox.Pruner) { <-ctx.Done() }
	t.Cleanup(func() { runOutboxPruner = old })
}

func TestRun_Success(t *testing.T) {
	withoutPruner(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	t.Setenv("HTTP_PORT", testHTTPPort) // bound to a kernel-assigned port by TestMain's wrapper
	envFn := func(s string) string { return "0" }

	dbDialFn := func(dsn string) (*gorm.DB, error) {
		return &gorm.DB{}, nil
	}

	rabbitConnFn := func(url string) rmqConnManager {
		return &mockConnManager{}
	}

	runMigrationsFn := func(dsn string) error {
		return nil
	}

	newPublisherFn := func(string) (rabbitmq.Publisher, error) {
		return &mockPublisher{}, nil
	}

	newListenerFn := func(connMgr rmqConnManager, _ bool) (*rabbitTransport.Listener, error) {
		return nil, nil
	}

	err := run(ctx, envFn, dbDialFn, rabbitConnFn, runMigrationsFn, newPublisherFn, newListenerFn, logger)
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}

	// For coverage of listener error handling in go routine, we let it sleep a bit
	time.Sleep(20 * time.Millisecond)
}

func TestRun_DBError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	envFn := func(s string) string { return "" }

	dbDialFn := func(dsn string) (*gorm.DB, error) {
		return nil, fmt.Errorf("mock db error")
	}

	err := run(ctx, envFn, dbDialFn, nil, nil, nil, nil, logger)
	if err == nil || err.Error() != "failed to connect to database: mock db error" {
		t.Fatalf("expected db error, got %v", err)
	}
}

func TestRun_MigrationError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	dbDialFn := func(dsn string) (*gorm.DB, error) { return &gorm.DB{}, nil }
	runMigrationsFn := func(dsn string) error { return fmt.Errorf("mock migration error") }

	err := run(ctx, func(s string) string { return "" }, dbDialFn, nil, runMigrationsFn, nil, nil, logger)
	if err == nil || err.Error() != "failed to run migrations: mock migration error" {
		t.Fatalf("expected migration error, got %v", err)
	}
}

func TestRun_RabbitConnError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	dbDialFn := func(dsn string) (*gorm.DB, error) { return &gorm.DB{}, nil }
	runMigrationsFn := func(dsn string) error { return nil }

	rabbitConnFn := func(url string) rmqConnManager {
		return &mockConnManager{connectErr: fmt.Errorf("failed to dial: mock dial error")}
	}

	err := run(ctx, func(s string) string { return "" }, dbDialFn, rabbitConnFn, runMigrationsFn, nil, nil, logger)
	if err == nil || err.Error() != "failed to connect to rabbitmq: failed to dial: mock dial error" {
		t.Fatalf("expected rabbit error, got %v", err)
	}
}

func TestRun_PublisherError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	dbDialFn := func(dsn string) (*gorm.DB, error) { return &gorm.DB{}, nil }
	runMigrationsFn := func(dsn string) error { return nil }

	rabbitConnFn := func(url string) rmqConnManager {
		return &mockConnManager{}
	}

	newPublisherFn := func(string) (rabbitmq.Publisher, error) {
		return nil, fmt.Errorf("mock pub error")
	}

	err := run(ctx, func(s string) string { return "" }, dbDialFn, rabbitConnFn, runMigrationsFn, newPublisherFn, nil, logger)
	if err == nil || err.Error() != "failed to create publisher: mock pub error" {
		t.Fatalf("expected publisher error, got %v", err)
	}
}

func TestRun_ListenerError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	dbDialFn := func(dsn string) (*gorm.DB, error) { return &gorm.DB{}, nil }
	runMigrationsFn := func(dsn string) error { return nil }

	rabbitConnFn := func(url string) rmqConnManager {
		return &mockConnManager{}
	}

	newPublisherFn := func(string) (rabbitmq.Publisher, error) {
		return &mockPublisher{}, nil
	}

	newListenerFn := func(connMgr rmqConnManager, _ bool) (*rabbitTransport.Listener, error) {
		return nil, fmt.Errorf("mock listener error")
	}

	err := run(ctx, func(s string) string { return "" }, dbDialFn, rabbitConnFn, runMigrationsFn, newPublisherFn, newListenerFn, logger)
	if err == nil || err.Error() != "failed to create listener: mock listener error" {
		t.Fatalf("expected listener error, got %v", err)
	}
}

func TestWaitDone(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	t.Run("returns true once the goroutine is done", func(t *testing.T) {
		done := make(chan struct{})
		close(done)
		if !waitDone(done, time.Second, "outbox worker", logger) {
			t.Fatal("expected the wait to report completion")
		}
	})

	t.Run("gives up after the timeout when the goroutine is stuck", func(t *testing.T) {
		start := time.Now()
		if waitDone(make(chan struct{}), 50*time.Millisecond, "outbox worker", logger) {
			t.Fatal("expected the wait to time out")
		}
		if time.Since(start) > 5*time.Second {
			t.Fatal("the wait was not bounded")
		}
	})
}

func TestRun_RejectsInvalidHTTPPort(t *testing.T) {
	t.Setenv("HTTP_PORT", "0")
	dialed := false
	dbDialFn := func(string) (*gorm.DB, error) {
		dialed = true
		return nil, fmt.Errorf("must not be reached")
	}

	err := run(context.Background(), func(string) string { return "" }, dbDialFn, nil, nil, nil, nil,
		slog.New(slog.NewTextHandler(os.Stdout, nil)))

	if err == nil || !strings.Contains(err.Error(), `invalid HTTP_PORT "0"`) {
		t.Fatalf("expected an invalid port error, got %v", err)
	}
	if dialed {
		t.Fatal("the database was dialled before the port was validated")
	}
}

// An unusable retention stops the start before the database is dialled, naming the variable.
func TestRun_RejectsInvalidOutboxRetention(t *testing.T) {
	t.Setenv("PARTY_MANAGEMENT_OUTBOX_RETENTION", "soon")
	dialed := false
	dbDialFn := func(string) (*gorm.DB, error) { dialed = true; return nil, fmt.Errorf("dialled") }

	err := run(context.Background(), func(string) string { return "" }, dbDialFn, nil, nil, nil, nil,
		slog.New(slog.NewTextHandler(os.Stdout, nil)))

	if err == nil || !strings.Contains(err.Error(), "PARTY_MANAGEMENT_OUTBOX_RETENTION") {
		t.Fatalf("expected an invalid retention error, got %v", err)
	}
	if dialed {
		t.Fatal("the database was dialled before the retention was validated")
	}
}

// run starts the pruner of published outbox rows and waits for it to stop before returning.
func TestRun_StartsAndStopsTheOutboxPruner(t *testing.T) {
	started, stopped := make(chan struct{}), make(chan struct{})
	old := runOutboxPruner
	runOutboxPruner = func(ctx context.Context, _ *outbox.Pruner) {
		close(started)
		<-ctx.Done()
		close(stopped)
	}
	t.Cleanup(func() { runOutboxPruner = old })
	t.Setenv("HTTP_PORT", testHTTPPort)
	dbDialFn, rabbitConnFn, runMigrationsFn, newPublisherFn := mockDeps()
	newListenerFn := func(rmqConnManager, bool) (*rabbitTransport.Listener, error) { return nil, nil }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, os.Getenv, dbDialFn, rabbitConnFn, runMigrationsFn, newPublisherFn, newListenerFn,
			slog.New(slog.NewTextHandler(os.Stdout, nil)))
	}()

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the pruner did not start")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	default:
		t.Fatal("run returned before the pruner stopped")
	}
}
