package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"gorm.io/gorm"

	"tmf/pkg/outbox"
	"tmf/pkg/rabbitmq"
	transportRabbit "tmf/services/customer-management/internal/transport/rabbitmq"
)

type mockPublisher struct{ closeErr error }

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
	return m.closeErr
}

type mockConsumer struct {
	subscribeErr error
	closed       atomic.Int32
}

func (m *mockConsumer) Consume(handler func(msg amqp.Delivery)) error {
	return nil
}

func (m *mockConsumer) Subscribe(routingKey string, handler rabbitmq.ConsumerHandler) error {
	return m.subscribeErr
}

func (m *mockConsumer) Close() error {
	m.closed.Add(1)
	return nil
}

func init() {
	_, filename, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(filename), "../..")
	_ = os.Chdir(dir)
}

func TestGetEnv(t *testing.T) {
	_ = os.Setenv("TEST_KEY", "TEST_VALUE")
	defer func() { _ = os.Unsetenv("TEST_KEY") }()

	if val := getEnv("TEST_KEY", "fallback"); val != "TEST_VALUE" {
		t.Errorf("expected TEST_VALUE, got %s", val)
	}

	if val := getEnv("NON_EXISTENT_KEY", "fallback"); val != "fallback" {
		t.Errorf("expected fallback, got %s", val)
	}
}

func TestRun_DBError(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	envFn := func(k, f string) string {
		if k == "POSTGRES_URL" {
			return "invalid_dsn"
		}
		return f
	}

	dbDialFn := func(dsn string) (*gorm.DB, error) {
		return nil, fmt.Errorf("mock db dial error")
	}

	rabbitDialFn := func(url string) (*amqp.Connection, error) {
		return nil, nil // unreached
	}

	runMigrationsFn := func(string) error {
		return fmt.Errorf("failed to create migration instance")
	}

	newPublisherFn := func(string) (rabbitmq.Publisher, error) { return nil, nil }
	newListenerFn := func(*amqp.Connection) (commandListener, error) { return nil, nil }
	newRpcConsumerFn := func(*amqp.Connection) (rabbitmq.Consumer, error) { return nil, nil }

	err := run(ctx, erasureTestEnv(envFn), dbDialFn, rabbitDialFn, runMigrationsFn, newPublisherFn, newListenerFn, newRpcConsumerFn, logger)
	if err == nil {
		t.Fatal("expected error from invalid DB URL, got nil")
	}
	if !strings.Contains(err.Error(), "failed to create migration instance") && !strings.Contains(err.Error(), "failed to run migrations") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestRun_DBOpenError(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	envFn := func(k, f string) string {
		if k == "POSTGRES_URL" {
			// This bypasses migrate parse error but fails dialing
			return "postgres://invalid"
		}
		return f
	}

	dbDialFn := func(dsn string) (*gorm.DB, error) {
		return nil, fmt.Errorf("mock db connection error")
	}

	rabbitDialFn := func(url string) (*amqp.Connection, error) {
		return nil, nil // unreached
	}

	runMigrationsFn := func(string) error {
		return nil
	}

	newPublisherFn := func(string) (rabbitmq.Publisher, error) { return nil, nil }
	newListenerFn := func(*amqp.Connection) (commandListener, error) { return nil, nil }
	newRpcConsumerFn := func(*amqp.Connection) (rabbitmq.Consumer, error) { return nil, nil }

	err := run(ctx, erasureTestEnv(envFn), dbDialFn, rabbitDialFn, runMigrationsFn, newPublisherFn, newListenerFn, newRpcConsumerFn, logger)
	if err == nil {
		t.Fatal("expected error from DB dial, got nil")
	}
	if !strings.Contains(err.Error(), "mock db connection error") {
		t.Errorf("expected mock db connection error, got %v", err)
	}
}

func TestRunMigrations_Error(t *testing.T) {
	err := runMigrations("invalid_dsn")
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestRun_RabbitError(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	envFn := func(k, f string) string {
		if k == "POSTGRES_URL" {
			// This URL will pass migration parsing but will fail to connect,
			// allowing the execution to reach the rabbitmq dial.
			return "postgres://invalid"
		}
		return f
	}

	dbDialFn := func(dsn string) (*gorm.DB, error) {
		return sharedDB, nil
	}

	rabbitDialFn := func(url string) (*amqp.Connection, error) {
		return nil, fmt.Errorf("mock rabbit connection error")
	}

	runMigrationsFn := func(string) error {
		return nil
	}

	newPublisherFn := func(string) (rabbitmq.Publisher, error) { return nil, nil }
	newListenerFn := func(*amqp.Connection) (commandListener, error) { return nil, nil }
	newRpcConsumerFn := func(*amqp.Connection) (rabbitmq.Consumer, error) { return nil, nil }

	err := run(ctx, erasureTestEnv(envFn), dbDialFn, rabbitDialFn, runMigrationsFn, newPublisherFn, newListenerFn, newRpcConsumerFn, logger)
	if err == nil {
		t.Fatal("expected error from RabbitMQ dial, got nil")
	}
	if !strings.Contains(err.Error(), "mock rabbit connection error") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestRun_PublisherError(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	envFn := func(k, f string) string { return f }
	dbDialFn := func(string) (*gorm.DB, error) {
		return sharedDB, nil
	}
	rabbitDialFn := func(string) (*amqp.Connection, error) { return amqp.Dial(rabbitURL) }
	runMigrationsFn := func(string) error { return nil }
	newPublisherFn := func(string) (rabbitmq.Publisher, error) {
		return nil, fmt.Errorf("mock publisher error")
	}
	newListenerFn := func(*amqp.Connection) (commandListener, error) { return nil, nil }
	newRpcConsumerFn := func(*amqp.Connection) (rabbitmq.Consumer, error) { return nil, nil }

	err := run(ctx, erasureTestEnv(envFn), dbDialFn, rabbitDialFn, runMigrationsFn, newPublisherFn, newListenerFn, newRpcConsumerFn, logger)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "mock publisher error") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestRun_ListenerError(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	envFn := func(k, f string) string { return f }
	dbDialFn := func(string) (*gorm.DB, error) {
		return sharedDB, nil
	}
	rabbitDialFn := func(string) (*amqp.Connection, error) { return amqp.Dial(rabbitURL) }
	runMigrationsFn := func(string) error { return nil }
	newPublisherFn := func(string) (rabbitmq.Publisher, error) { return &mockPublisher{}, nil }
	newListenerFn := func(*amqp.Connection) (commandListener, error) {
		return nil, fmt.Errorf("mock listener error")
	}
	rpcConsumer := &mockConsumer{}
	newRpcConsumerFn := func(*amqp.Connection) (rabbitmq.Consumer, error) { return rpcConsumer, nil }

	err := run(ctx, erasureTestEnv(envFn), dbDialFn, rabbitDialFn, runMigrationsFn, newPublisherFn, newListenerFn, newRpcConsumerFn, logger)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "mock listener error") {
		t.Errorf("unexpected error message: %v", err)
	}
	if got := rpcConsumer.closed.Load(); got == 0 {
		t.Error("the RPC consumer built before the listener failed must be closed")
	}
}

func TestRun_RpcConsumerError(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	envFn := func(k, f string) string { return f }
	dbDialFn := func(string) (*gorm.DB, error) {
		return sharedDB, nil
	}
	rabbitDialFn := func(string) (*amqp.Connection, error) { return amqp.Dial(rabbitURL) }
	runMigrationsFn := func(string) error { return nil }
	newPublisherFn := func(string) (rabbitmq.Publisher, error) { return &mockPublisher{}, nil }
	newListenerFn := func(*amqp.Connection) (commandListener, error) {
		return &transportRabbit.Listener{}, nil
	}
	newRpcConsumerFn := func(*amqp.Connection) (rabbitmq.Consumer, error) {
		return nil, fmt.Errorf("mock rpc consumer error")
	}

	err := run(ctx, erasureTestEnv(envFn), dbDialFn, rabbitDialFn, runMigrationsFn, newPublisherFn, newListenerFn, newRpcConsumerFn, logger)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "mock rpc consumer error") {
		t.Errorf("unexpected error message: %v", err)
	}
}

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
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	envFn := func(k, f string) string { // the test port is bound to a kernel-assigned one by TestMain's wrapper
		if k == "HTTP_PORT" {
			return testHTTPPort
		}
		if k == "CUSTOMER_MANAGEMENT_OUTBOX_RETENTION" || k == "APP_ENV" || strings.HasPrefix(k, "ERASURE_") {
			return f // erasureTestEnv fills these
		}
		return "0"
	}
	dbDialFn := func(string) (*gorm.DB, error) {
		return sharedDB, nil
	}
	rabbitDialFn := func(string) (*amqp.Connection, error) { return amqp.Dial(rabbitURL) }
	runMigrationsFn := func(string) error { return nil }
	newPublisherFn := func(string) (rabbitmq.Publisher, error) { return &mockPublisher{}, nil }
	newListenerFn := func(*amqp.Connection) (commandListener, error) {
		return nil, nil
	}
	newRpcConsumerFn := func(*amqp.Connection) (rabbitmq.Consumer, error) { return &mockConsumer{}, nil }

	err := run(ctx, erasureTestEnv(envFn), dbDialFn, rabbitDialFn, runMigrationsFn, newPublisherFn, newListenerFn, newRpcConsumerFn, logger)
	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}
}

func TestMain_Func(t *testing.T) {
	// Backup original os.Exit and restore it after
	oldOsExit := osExit
	defer func() { osExit = oldOsExit }()

	var exitCode int
	osExit = func(code int) {
		exitCode = code
	}

	_ = os.Setenv("POSTGRES_URL", "invalid_dsn")
	defer func() { _ = os.Unsetenv("POSTGRES_URL") }()

	main()

	if exitCode != 1 {
		t.Errorf("expected exit code 1, got %d", exitCode)
	}
}

var sharedDB *gorm.DB = &gorm.DB{}

func TestHTTPPort(t *testing.T) {
	get := func(v string) func(string, string) string {
		return func(k, def string) string {
			if v == "" {
				return def
			}
			return v
		}
	}
	p, err := httpPort(get(""))
	if err != nil || p != "8081" {
		t.Fatalf("default: got %q, %v", p, err)
	}
	for _, ok := range []string{"1", "9090", "65535"} {
		if p, err := httpPort(get(ok)); err != nil || p != ok {
			t.Errorf("HTTP_PORT=%q: got %q, %v", ok, p, err)
		}
	}
	for _, bad := range []string{"0", "-1", "65536", "99999", "http", "80.5", " 80"} {
		if _, err := httpPort(get(bad)); err == nil || !strings.Contains(err.Error(), "invalid HTTP_PORT") {
			t.Errorf("HTTP_PORT=%q: expected an invalid port error, got %v", bad, err)
		}
	}
}

// A set-but-empty HTTP_PORT (os.LookupEnv reports it as set) means "use the default" in every
// service; it is not a startup error and not an ephemeral port.
func TestHTTPPort_EmptyUsesTheDefault(t *testing.T) {
	p, err := httpPort(func(string, string) string { return "" })
	if err != nil || p != "8081" {
		t.Fatalf("HTTP_PORT empty: got %q, %v; want 8081", p, err)
	}
}

func TestRun_RejectsInvalidHTTPPort(t *testing.T) {
	migrated, dialed := false, false
	// Every dependency is a stub that fails cleanly, so a broken validation surfaces as an
	// assertion failure below instead of a nil-pointer panic.
	err := run(context.Background(),
		func(k, f string) string {
			if k == "HTTP_PORT" {
				return "0"
			}
			return f
		},
		func(string) (*gorm.DB, error) { dialed = true; return nil, errors.New("db dialed") },
		func(string) (*amqp.Connection, error) { dialed = true; return nil, errors.New("rabbit dialed") },
		func(string) error { migrated = true; return nil },
		nil, nil, nil, slog.New(slog.NewTextHandler(os.Stdout, nil)))
	if err == nil {
		t.Fatal("expected an invalid port error, got nil")
	}
	if !strings.Contains(err.Error(), `invalid HTTP_PORT "0"`) {
		t.Fatalf("expected an invalid port error, got %v", err)
	}
	if dialed {
		t.Fatal("a dependency was dialed before the port was validated")
	}
	if migrated {
		t.Fatal("migrations ran before the port was validated")
	}
}

// erasureTestEnv adds the erasure settings the service refuses to start without (keys under
// APP_ENV=test, the expected services, the journal credential: the S3 client makes no request on
// creation) to a test's environment, which wins where it sets the same variable.
var erasureEnvDefaults = map[string]string{
	"APP_ENV":                    "test",
	"ERASURE_EXPECTED_SERVICES":  "account-payment",
	"ERASURE_JOURNAL_ENDPOINT":   "127.0.0.1:1",
	"ERASURE_JOURNAL_BUCKET":     "journal",
	"ERASURE_JOURNAL_ACCESS_KEY": "append-only",
	"ERASURE_JOURNAL_SECRET_KEY": "secret",
	"ERASURE_JOURNAL_INSECURE":   "true",
}

func erasureTestEnv(base func(k, f string) string) func(k, f string) string {
	defaults := erasureEnvDefaults
	return func(k, f string) string {
		if v := base(k, ""); v != "" {
			return v
		}
		if d, ok := defaults[k]; ok {
			return d
		}
		return base(k, f)
	}
}
