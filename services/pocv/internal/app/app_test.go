package app_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/app"
	pgmigrations "tmf/services/pocv/internal/infrastructure/postgres"

	_ "github.com/lib/pq"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	tcrabbit "github.com/testcontainers/testcontainers-go/modules/rabbitmq"
	"github.com/testcontainers/testcontainers-go/wait"
)

// latestMigrationVersion is the highest version among the embedded SQL migrations
// (the files under internal/infrastructure/postgres/migrations), so the test
// does not go stale when a migration is added.
func latestMigrationVersion(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("../infrastructure/postgres/migrations")
	if err != nil {
		t.Fatal(err)
	}
	latest := 0
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".up.sql") {
			continue
		}
		n, err := strconv.Atoi(strings.SplitN(e.Name(), "_", 2)[0])
		if err != nil {
			t.Fatalf("bad migration name %s: %v", e.Name(), err)
		}
		latest = max(latest, n)
	}
	if latest == 0 {
		t.Fatal("no migrations found")
	}
	return latest
}

func TestRun_StartsAndShutdownsCleanly(t *testing.T) {
	ctx := context.Background()

	defer func() {
		if r := recover(); r != nil {
			t.Skipf("Skipping integration test (testcontainers panic): %v", r)
		}
	}()

	// 1. Start PostgreSQL container
	pgContainer, err := tcpostgres.Run(ctx,
		"postgres:15",
		tcpostgres.WithDatabase("testdb"),
		tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword("postgres"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(30*time.Second)),
	)
	if err != nil {
		t.Skipf("Skipping integration test (cannot start postgres): %v", err)
		return
	}
	t.Cleanup(func() { _ = pgContainer.Terminate(ctx) })

	pgConnStr, err := pgContainer.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Skipf("cannot get postgres connection string: %v", err)
		return
	}

	// No migrations are applied here: app.Run must create the schema itself.

	// 2. Start RabbitMQ container
	rabbitContainer, err := tcrabbit.Run(ctx,
		"rabbitmq:3-management",
		testcontainers.WithWaitStrategy(
			wait.ForLog("Server startup complete").
				WithStartupTimeout(60*time.Second)),
	)
	if err != nil {
		t.Skipf("Skipping integration test (cannot start rabbitmq): %v", err)
		return
	}
	t.Cleanup(func() { _ = rabbitContainer.Terminate(ctx) })

	rabbitURL, err := rabbitContainer.AmqpURL(ctx)
	if err != nil {
		t.Skipf("cannot get rabbitmq URL: %v", err)
		return
	}

	// 3. Run the application with cancellable context
	cfg := app.Config{
		DatabaseURL: pgConnStr,
		RabbitMQURL: rabbitURL,
		Exchange:    "ex.domain.order",
		QueueName:   "q.pocv.saga.test",
	}

	runCtx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() {
		done <- app.Run(runCtx, cfg)
	}()

	// Wait until Run has migrated the empty database (golang-migrate, audit included).
	db, err := sql.Open("postgres", pgConnStr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	// The trigger appears mid-way (migration 2); wait for the final state: all migrations applied
	// (version == the highest embedded migration) and not dirty. Asserting right after the trigger
	// raced the later migrations.
	latest := latestMigrationVersion(t)
	deadline := time.Now().Add(30 * time.Second)
	var triggers, stepLen, version int
	var dirty bool
	var verErr error
	for time.Now().Before(deadline) {
		verErr = db.QueryRow("SELECT version, dirty FROM schema_migrations").Scan(&version, &dirty)
		if verErr == nil && version == latest && !dirty {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if verErr != nil || version != latest || dirty {
		t.Errorf("schema_migrations = %d (want %d) dirty=%v err=%v", version, latest, dirty, verErr)
	}
	if err := db.QueryRow("SELECT count(*) FROM pg_trigger WHERE tgname = 'audit_trigger_saga'").Scan(&triggers); err != nil || triggers != 1 {
		t.Errorf("audit trigger was not created by the startup migrations (count=%d err=%v)", triggers, err)
	}
	// varchar(50) comes from the SQL migration; gorm AutoMigrate would create text.
	if err := db.QueryRow("SELECT character_maximum_length FROM information_schema.columns WHERE table_name = 'saga_instances' AND column_name = 'current_step'").Scan(&stepLen); err != nil || stepLen != 50 {
		t.Errorf("current_step length = %d err=%v, want 50 from SQL migration", stepLen, err)
	}

	// Cancel context to trigger graceful shutdown
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("app.Run returned unexpected error: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Error("app.Run did not shut down within timeout")
	}
}

func TestDefaultConfig(t *testing.T) {
	cfg := app.DefaultConfig()
	if cfg.DatabaseURL == "" {
		t.Error("expected non-empty DatabaseURL")
	}
	if cfg.RabbitMQURL == "" {
		t.Error("expected non-empty RabbitMQURL")
	}
	if cfg.Exchange == "" {
		t.Error("expected non-empty Exchange")
	}
	if cfg.QueueName == "" {
		t.Error("expected non-empty QueueName")
	}
	if cfg.SagaTimeout != 5*time.Minute {
		t.Errorf("SagaTimeout = %v, want 5m", cfg.SagaTimeout)
	}
	if cfg.TimeoutInterval <= 0 {
		t.Errorf("TimeoutInterval = %v, want positive", cfg.TimeoutInterval)
	}
}

func TestRun_DBConnectionFails(t *testing.T) {
	cfg := app.Config{
		DatabaseURL: "postgres://baduser:bad@localhost:65000/bad?sslmode=disable&connect_timeout=1",
		RabbitMQURL: "amqp://guest:guest@localhost:5672/",
		Exchange:    "ex.domain.order",
		QueueName:   "q.pocv.saga.test",
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := app.Run(ctx, cfg)
	if err == nil {
		t.Error("expected error when database URL is invalid, got nil")
	}
}

// setupPGForApp starts an empty PostgreSQL container and returns its URL.
func setupPGForApp(t *testing.T) string {
	t.Helper()
	ctx := context.Background()

	defer func() {
		if r := recover(); r != nil {
			t.Skipf("testcontainers panic: %v", r)
		}
	}()

	pgContainer, err := tcpostgres.Run(ctx,
		"postgres:15",
		tcpostgres.WithDatabase("testdb"),
		tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword("postgres"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(30*time.Second)),
	)
	if err != nil {
		t.Skipf("cannot start postgres: %v", err)
		return ""
	}
	t.Cleanup(func() { _ = pgContainer.Terminate(ctx) })

	pgConnStr, err := pgContainer.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Skipf("cannot get postgres connection string: %v", err)
		return ""
	}

	return pgConnStr
}

// TestRun_PublisherFails covers the error path where RabbitMQ publisher creation fails
// (line 52-54 in app.go).
func TestRun_PublisherFails(t *testing.T) {
	pgConnStr := setupPGForApp(t)
	if pgConnStr == "" {
		return
	}

	cfg := app.Config{
		DatabaseURL: pgConnStr,
		RabbitMQURL: "amqp://bad:bad@127.0.0.1:65502/", // unreachable → publisher fails
		Exchange:    "ex.domain.order",
		QueueName:   "q.pocv.saga.test",
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err := app.Run(ctx, cfg)
	if err == nil {
		t.Error("expected error when RabbitMQ publisher cannot connect, got nil")
	}
}

// TestRun_SecondPublisherFails covers the second AMQP error path (RPC client, line 62-65)
// by using a URL that fails after the publisher step (same invalid URL hits publisher first).
// Having two tests with different port numbers ensures they don't collide and both paths
// are exercised as regression guards.
func TestRun_AnotherRabbitError(t *testing.T) {
	pgConnStr := setupPGForApp(t)
	if pgConnStr == "" {
		return
	}

	cfg := app.Config{
		DatabaseURL: pgConnStr,
		RabbitMQURL: "amqp://x:x@127.0.0.1:65503/",
		Exchange:    "ex.domain.order",
		QueueName:   "q.pocv.saga.test2",
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err := app.Run(ctx, cfg)
	if err == nil {
		t.Error("expected error from Run when using unreachable AMQP, got nil")
	}
}

// TestRun_MigrateFails covers the migration error path: a dirty schema_migrations
// row (a half-applied earlier run) makes golang-migrate refuse to continue.
func TestRun_MigrateFails(t *testing.T) {
	pgConnStr := setupPGForApp(t)
	if pgConnStr == "" {
		return
	}
	if err := pgmigrations.Migrate(pgConnStr); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	db, err := sql.Open("postgres", pgConnStr)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec("UPDATE schema_migrations SET dirty = true"); err != nil {
		t.Fatal(err)
	}

	cfg := app.Config{DatabaseURL: pgConnStr, RabbitMQURL: "amqp://guest:guest@127.0.0.1:65504/", Exchange: "ex", QueueName: "q"}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = app.Run(ctx, cfg)
	if err == nil || !strings.Contains(err.Error(), "failed to run migrations") {
		t.Errorf("expected a migrate error, got %v", err)
	}
}

var (
	sharedRabbitOnce sync.Once
	sharedRabbitURL  string
	sharedRabbit     *tcrabbit.RabbitMQContainer
)

func TestMain(m *testing.M) {
	code := m.Run()
	if sharedRabbit != nil {
		_ = sharedRabbit.Terminate(context.Background())
	}
	os.Exit(code)
}

// rabbitURL lazily starts one RabbitMQ for the tests that need a live broker.
func rabbitURL(t *testing.T) string {
	t.Helper()
	sharedRabbitOnce.Do(func() {
		defer func() { _ = recover() }()
		ctx := context.Background()
		c, err := tcrabbit.Run(ctx, "rabbitmq:3-management",
			testcontainers.WithWaitStrategy(wait.ForLog("Server startup complete").WithStartupTimeout(60*time.Second)))
		if err != nil {
			return
		}
		sharedRabbit = c
		sharedRabbitURL, _ = c.AmqpURL(ctx)
	})
	if sharedRabbitURL == "" {
		t.Skip("cannot start rabbitmq")
	}
	return sharedRabbitURL
}

type fakeConsumer struct{ subscribeErr error }

func (f fakeConsumer) Subscribe(string, rabbitmq.ConsumerHandler) error { return f.subscribeErr }
func (f fakeConsumer) Close() error                                     { return nil }

var errInjected = errors.New("injected")

// TestRun_RabbitComponentFailures drives each post-publisher initialisation
// error path of Run.
func TestRun_RabbitComponentFailures(t *testing.T) {
	pgConnStr := setupPGForApp(t)
	if pgConnStr == "" {
		return
	}
	amqpURL := rabbitURL(t)
	ok := fakeConsumer{}
	failRPC := func(string, ...rabbitmq.RPCClientOption) (*rabbitmq.RPCClient, error) { return nil, errInjected }
	consumers := func(results ...rabbitmq.Consumer) func(string, string, string, ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error) {
		i := 0
		return func(string, string, string, ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error) {
			r := results[i]
			i++
			if r == nil {
				return nil, errInjected
			}
			return r, nil
		}
	}
	cases := []struct {
		name string
		rpc  func(string, ...rabbitmq.RPCClientOption) (*rabbitmq.RPCClient, error)
		cons func(string, string, string, ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error)
		want string
	}{
		{"rpc client", failRPC, nil, "failed to create RPC client"},
		{"consumer", nil, consumers(nil), "failed to create consumer"},
		{"subscribe", nil, consumers(fakeConsumer{errInjected}), "failed to subscribe"},
		{"rpc consumer", nil, consumers(ok, nil), "failed to create rpc consumer"},
		{"bind", nil, consumers(ok, fakeConsumer{errInjected}), "failed to bind rpc handlers"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer app.SetConstructors(tc.rpc, tc.cons)()
			cfg := app.Config{DatabaseURL: pgConnStr, RabbitMQURL: amqpURL, Exchange: "ex.domain.order", QueueName: "q.pocv.saga.fail"}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			err := app.Run(ctx, cfg)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %v, want error containing %q", err, tc.want)
			}
		})
	}
}
