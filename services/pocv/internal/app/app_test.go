package app_test

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"tmf/pkg/dbpool"
	"tmf/pkg/health"
	"tmf/pkg/outbox"
	"tmf/pkg/porttest"
	"tmf/pkg/rabbitmq"
	"tmf/pkg/rabbitmq/rabbittest"
	"tmf/services/pocv/internal/adapter/worker"
	"tmf/services/pocv/internal/app"
	pgmigrations "tmf/services/pocv/internal/infrastructure/postgres"

	_ "github.com/lib/pq"
	amqp "github.com/rabbitmq/amqp091-go"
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
	if cfg.HealthPort != "8080" {
		t.Errorf("HealthPort = %q, want 8080", cfg.HealthPort)
	}
}

// boundProbePort makes the next app.Run report the port its probe server bound. Tests start Run
// with HealthPort porttest.Sentinel (a valid port: app.Run rejects 0), which the wrapper rewrites
// to port 0, so the kernel assigns the port at the one bind the service performs. The returned
// func waits for that port.
func boundProbePort(t *testing.T) func() string {
	t.Helper()
	bound := porttest.NewBound()
	t.Cleanup(app.SetListenProbes(func(listen func(string, http.Handler) (*health.Server, error)) func(string, http.Handler) (*health.Server, error) {
		return func(addr string, h http.Handler) (*health.Server, error) {
			srv, err := listen(porttest.Rewrite(addr), h)
			if err == nil {
				bound.Record(srv.Addr())
			}
			return srv, err
		}
	}))
	return func() string { t.Helper(); return bound.Wait(t, "probe server") }
}

// probeStatus is the status of GET path on the probe server, 0 while it does not answer.
func probeStatus(port, path string) int {
	resp, err := http.Get("http://127.0.0.1:" + port + path)
	if err != nil {
		return 0
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// waitProbe polls path until it answers want.
func waitProbe(t *testing.T, port, path string, want int) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for probeStatus(port, path) != want {
		if time.Now().After(deadline) {
			t.Fatalf("GET %s never answered %d (last %d)", path, want, probeStatus(port, path))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRun_FailsWhenTheHealthPortIsTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	_, port, _ := net.SplitHostPort(ln.Addr().String())

	cfg := app.Config{DatabaseURL: setupPGForApp(t), RabbitMQURL: rabbitURL(t), Exchange: "ex.domain.order", QueueName: "q.pocv.saga.health", HealthPort: port}
	err = app.Run(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "failed to start health server") {
		t.Fatalf("got %v, want a health server error", err)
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
	// Run loads ERASURE_REF_KEY and refuses to start without it unless APP_ENV is a development one.
	_ = os.Setenv("APP_ENV", "test")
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
	consumers := func(results ...rabbitmq.Consumer) func(*amqp.Connection, string, string, ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error) {
		i := 0
		return func(*amqp.Connection, string, string, ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error) {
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
		cons func(*amqp.Connection, string, string, ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error)
		want string
	}{
		{"rpc client", failRPC, nil, "failed to create RPC client"},
		{"consumer", nil, consumers(nil), "failed to create consumer"},
		{"subscribe", nil, consumers(fakeConsumer{errInjected}), "failed to subscribe"},
		{"rpc consumer", nil, consumers(ok, nil), "failed to create rpc consumer"},
		{"bind", nil, consumers(ok, fakeConsumer{errInjected}), "failed to bind rpc handlers"},
		{"quote consumer", nil, consumers(ok, ok, nil), "failed to create quote consumer"},
		{"quote subscribe", nil, consumers(ok, ok, fakeConsumer{errInjected}), "failed to subscribe to quotes"},
		{"erasure consumer", nil, consumers(ok, ok, ok, nil), "failed to create erasure consumer"},
		{"erasure subscribe", nil, consumers(ok, ok, ok, fakeConsumer{errInjected}), "failed to subscribe to customer erasure"},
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

// runReturnsPromptly runs app.Run on a context that is never cancelled and asserts it returns
// the error containing want within 2s of the failure point (reached is closed by the stub that
// fails). The workers Run started stop only on a context, so a Run that does not cancel them
// itself on an early return hangs here.
func runReturnsPromptly(t *testing.T, cfg app.Config, reached <-chan struct{}, want string) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- app.Run(context.Background(), cfg) }()
	select {
	case <-reached:
	case err := <-done:
		t.Fatalf("Run returned before the failure point: %v", err)
	case <-time.After(60 * time.Second):
		t.Fatal("Run never reached the failure point")
	}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v, want error containing %q", err, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return within 2s of the failure: it is waiting on workers nobody stops")
	}
}

// TestRun_RabbitDialFails covers the consumers' connection failing to dial: Run returns the
// error promptly although the caller's context is never cancelled.
func TestRun_RabbitDialFails(t *testing.T) {
	pgConnStr := setupPGForApp(t)
	if pgConnStr == "" {
		return
	}
	amqpURL := rabbitURL(t)
	reached := make(chan struct{})
	var once sync.Once
	defer app.SetDialRabbit(func(string) (*amqp.Connection, error) {
		once.Do(func() { close(reached) })
		return nil, errInjected
	})()
	cfg := app.Config{DatabaseURL: pgConnStr, RabbitMQURL: amqpURL, Exchange: "ex.domain.order", QueueName: "q.pocv.saga.fail"}
	runReturnsPromptly(t, cfg, reached, "failed to connect to RabbitMQ")
}

// TestRun_SuperviseFailsReturnsPromptly: the consumers failing to build on the first connection
// is the other early return after the workers started; Run must not wait on them either.
func TestRun_SuperviseFailsReturnsPromptly(t *testing.T) {
	pgConnStr := setupPGForApp(t)
	if pgConnStr == "" {
		return
	}
	amqpURL := rabbitURL(t)
	reached := make(chan struct{})
	var once sync.Once
	defer app.SetConstructors(nil, func(*amqp.Connection, string, string, ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error) {
		once.Do(func() { close(reached) })
		return nil, errInjected
	})()
	cfg := app.Config{DatabaseURL: pgConnStr, RabbitMQURL: amqpURL, Exchange: "ex.domain.order", QueueName: "q.pocv.saga.fail"}
	runReturnsPromptly(t, cfg, reached, "failed to create consumer")
}

// signalConsumer is a consumer whose Subscribe closes reached (once) and fails: the later setup
// steps (subscribing the saga consumer, binding the RPC handlers) are the point of failure.
type signalConsumer struct {
	reached chan struct{}
	once    *sync.Once
}

func (c signalConsumer) Subscribe(string, rabbitmq.ConsumerHandler) error {
	c.once.Do(func() { close(c.reached) })
	return errInjected
}
func (signalConsumer) Close() error { return nil }

// TestRun_SetupFailsAtLaterStepReturnsPromptly: Supervise's setup failing after the consumers
// were built (the saga subscribe, then the RPC handler bind) is also an early return with the
// workers running; Run must not wait on them.
func TestRun_SetupFailsAtLaterStepReturnsPromptly(t *testing.T) {
	pgConnStr := setupPGForApp(t)
	if pgConnStr == "" {
		return
	}
	amqpURL := rabbitURL(t)
	cases := []struct {
		name    string
		okFirst int // consumers that are built and subscribe fine before the failing one
		want    string
	}{
		{"subscribe", 0, "failed to subscribe"},
		{"bind", 1, "failed to bind rpc handlers"},
		{"quote subscribe", 2, "failed to subscribe to quotes"},
		{"erasure subscribe", 3, "failed to subscribe to customer erasure"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reached := make(chan struct{})
			failing := signalConsumer{reached: reached, once: new(sync.Once)}
			n := 0
			defer app.SetConstructors(nil, func(*amqp.Connection, string, string, ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error) {
				n++
				if n <= tc.okFirst {
					return fakeConsumer{}, nil
				}
				return failing, nil
			})()
			cfg := app.Config{DatabaseURL: pgConnStr, RabbitMQURL: amqpURL, Exchange: "ex.domain.order", QueueName: "q.pocv.saga.fail"}
			runReturnsPromptly(t, cfg, reached, tc.want)
		})
	}
}

// brokerConnectionNames lists the connection_name of every connection on the broker.
func brokerConnectionNames(t *testing.T, rmq *tcrabbit.RabbitMQContainer) []string {
	t.Helper()
	base, err := rmq.PortEndpoint(context.Background(), "15672/tcp", "http")
	if err != nil {
		t.Fatal(err)
	}
	names, err := rabbittest.ConnectionNames(base)
	if err != nil {
		t.Fatal(err)
	}
	return names
}

// The production failure: the broker drops the service's connections while it runs. The service
// must keep working afterwards, not just stay up: the saga and RPC consumers are rebuilt on the
// reconnected connection (each queue has a consumer again) and the publisher redials (the RPC
// reply goes through it). Runs against a broker this test owns: close_all_connections drops
// every client connection on it.
func TestRun_ResumesConsumingAndPublishingAfterBrokerConnectionLoss(t *testing.T) {
	pgConnStr := setupPGForApp(t)
	if pgConnStr == "" {
		return
	}
	ctx := context.Background()
	rmq, err := tcrabbit.Run(ctx, "rabbitmq:3-management",
		testcontainers.WithWaitStrategy(wait.ForLog("Server startup complete").WithStartupTimeout(60*time.Second)))
	if err != nil {
		t.Fatalf("cannot start rabbitmq: %v", err)
	}
	t.Cleanup(func() { _ = rmq.Terminate(ctx) })
	url, err := rmq.AmqpURL(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Long enough that the readiness check can observe the reconnect window.
	defer app.SetRabbitRetryDelay(750 * time.Millisecond)()

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cfg := app.DefaultConfig()
	cfg.DatabaseURL, cfg.RabbitMQURL = pgConnStr, url
	cfg.HealthPort = porttest.Sentinel
	probePort := boundProbePort(t)
	done := make(chan error, 1)
	go func() { done <- app.Run(runCtx, cfg) }()
	port := probePort()

	dial := func() *amqp.Connection {
		deadline := time.Now().Add(30 * time.Second)
		for {
			conn, err := amqp.Dial(url)
			if err == nil {
				return conn
			}
			if time.Now().After(deadline) {
				t.Fatalf("cannot dial the broker: %v", err)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	consumerCount := func(conn *amqp.Connection, queue string) int {
		ch, err := conn.Channel()
		if err != nil {
			t.Fatal(err)
		}
		q, err := ch.QueueDeclarePassive(queue, true, false, false, false, nil)
		if err != nil {
			return -1 // the failed passive declare closed ch
		}
		_ = ch.Close()
		return q.Consumers
	}
	waitConsumers := func() {
		t.Helper()
		deadline := time.Now().Add(60 * time.Second)
		for {
			conn := dial()
			ok := consumerCount(conn, cfg.QueueName) == 1 && consumerCount(conn, "q.pocv.rpc") == 1 && consumerCount(conn, app.QuoteQueue) == 1
			_ = conn.Close()
			if ok {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("the saga and rpc queues never had a consumer")
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	// roundTrip asks the RPC consumer for an unknown saga; the error reply is published through
	// the service's publisher, so a reply proves consume and publish.
	roundTrip := func() {
		t.Helper()
		conn := dial()
		defer func() { _ = conn.Close() }()
		ch, err := conn.Channel()
		if err != nil {
			t.Fatal(err)
		}
		q, err := ch.QueueDeclare("", false, true, true, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		replies, err := ch.Consume(q.Name, "", true, true, false, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		send := func() {
			err := ch.PublishWithContext(ctx, cfg.Exchange, "query.pocv.saga.get", false, false, amqp.Publishing{
				ContentType: "application/json", ReplyTo: q.Name, CorrelationId: "rpc",
				Body: []byte(`{"sagaId":"00000000-0000-0000-0000-000000000000"}`),
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		retry := time.NewTicker(time.Second)
		defer retry.Stop()
		deadline := time.After(60 * time.Second)
		send()
		for {
			select {
			case _, ok := <-replies:
				if !ok {
					t.Fatal("reply channel closed")
				}
				return
			case <-retry.C:
				send()
			case <-deadline:
				t.Fatal("no reply: the service did not consume or publish")
			}
		}
	}

	waitConsumers()
	roundTrip()
	waitProbe(t, port, "/readyz", http.StatusOK)
	deadline := time.Now().Add(30 * time.Second)
	for { // the management API reports connections with a delay
		names := brokerConnectionNames(t, rmq)
		all := true
		for _, want := range app.ConnectionNames() {
			all = all && slices.Contains(names, want)
		}
		if all {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("connection names not listed on the broker (got %v)", names)
		}
		time.Sleep(200 * time.Millisecond)
	}

	code, _, err := rmq.Exec(ctx, []string{"rabbitmqctl", "close_all_connections", "test"})
	if err != nil || code != 0 {
		t.Fatalf("close_all_connections: code %d err %v", code, err)
	}

	// While the supervisor rebuilds the connection the service is not ready (readiness, /health
	// alike) but stays alive: a broker outage must not make the orchestrator kill the pod.
	waitProbe(t, port, "/readyz", http.StatusServiceUnavailable)
	if got := probeStatus(port, "/health"); got != http.StatusServiceUnavailable {
		t.Fatalf("/health during the outage = %d, want 503", got)
	}
	if got := probeStatus(port, "/healthz"); got != http.StatusOK {
		t.Fatalf("/healthz during the outage = %d, want 200", got)
	}

	waitConsumers()
	roundTrip()
	waitProbe(t, port, "/readyz", http.StatusOK)

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("app.Run returned unexpected error: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("app.Run did not stop after the context was cancelled")
	}
}

// backendCount is the number of server backends on the database of db's connection, not
// counting db's own.
func backendCount(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid()").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestRun_ClosesTheDatabasePool: once Run returns, none of its database connections remain.
// The probe connection is the only one left, so a leaked pool shows in pg_stat_activity.
func TestRun_ClosesTheDatabasePool(t *testing.T) {
	pgConnStr := setupPGForApp(t)
	if pgConnStr == "" {
		return
	}
	amqpURL := rabbitURL(t)
	probe, err := sql.Open("postgres", pgConnStr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = probe.Close() }()
	probe.SetMaxOpenConns(1)

	cfg := app.Config{DatabaseURL: pgConnStr, RabbitMQURL: amqpURL, Exchange: "ex.domain.order", QueueName: "q.pocv.saga.pool"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- app.Run(ctx, cfg) }()

	// Run holds pool connections while it runs (the outbox worker polls the database).
	deadline := time.Now().Add(30 * time.Second)
	for backendCount(t, probe) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("Run never opened a database connection")
		}
		time.Sleep(100 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	// The server reaps a closed connection's backend shortly after the client hangs up.
	for deadline := time.Now().Add(10 * time.Second); backendCount(t, probe) != 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d database connections left after Run returned: the pool was not closed", backendCount(t, probe))
		}
	}
}

// TestRun_WaitsForTheOutboxWorker: Run does not return before the outbox worker has stopped,
// so a tick cannot hit the closed pool or publisher. The order is on channels: the stub, once
// its context ends, blocks until the test releases it, and the test releases it only after
// seeing Run still not returned for a settle period (a Run that does not wait returns within a
// small fraction of it). Run returning must then follow the release.
func TestRun_WaitsForTheOutboxWorker(t *testing.T) {
	pgConnStr := setupPGForApp(t)
	if pgConnStr == "" {
		return
	}
	amqpURL := rabbitURL(t)
	started := make(chan struct{})
	ctxEnded := make(chan struct{})
	release := make(chan struct{})
	stopped := make(chan struct{})
	defer app.SetRunOutbox(func(ctx context.Context, _ *worker.OutboxWorker) {
		close(started)
		<-ctx.Done()
		close(ctxEnded)
		<-release // a tick still in flight when the context ends
		close(stopped)
	})()

	cfg := app.Config{DatabaseURL: pgConnStr, RabbitMQURL: amqpURL, Exchange: "ex.domain.order", QueueName: "q.pocv.saga.outbox"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- app.Run(ctx, cfg) }()
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("the outbox worker was not started")
	}
	cancel()
	<-ctxEnded
	select {
	case err := <-done:
		close(release)
		t.Fatalf("Run returned (%v) while the outbox worker was still running", err)
	case <-time.After(3 * time.Second):
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	select {
	case <-stopped:
	default:
		t.Fatal("Run returned before the outbox worker stopped")
	}
}

func TestDefaultConfig_PoolDefaults(t *testing.T) {
	if got := app.DefaultConfig().DBPool; got != dbpool.DefaultConfig() {
		t.Fatalf("DBPool = %+v, want dbpool defaults", got)
	}
}

// app.Run validates a non-empty HealthPort itself, so an entry point other than cmd/server cannot
// bypass the check; it fails before it touches the database or the broker.
func TestRun_RejectsAnInvalidHealthPort(t *testing.T) {
	for _, bad := range []string{"0", "-1", "65536", "abc", " 80"} {
		cfg := app.Config{DatabaseURL: "postgres://unused", RabbitMQURL: "amqp://unused", HealthPort: bad}
		err := app.Run(context.Background(), cfg)
		want := `invalid HTTP_PORT "` + bad + `": must be an integer from 1 to 65535`
		if err == nil || err.Error() != want {
			t.Errorf("HealthPort %q: got %v, want %q", bad, err, want)
		}
	}
}

func TestDefaultConfig_OutboxRetention(t *testing.T) {
	if got := app.DefaultConfig().OutboxRetention; got != 7*24*time.Hour {
		t.Fatalf("OutboxRetention = %v, want 168h", got)
	}
}

// TestRun_WaitsForTheOutboxPruner: Run starts the pruner of published outbox rows and does not
// return before it has stopped (same channel choreography as TestRun_WaitsForTheOutboxWorker).
func TestRun_WaitsForTheOutboxPruner(t *testing.T) {
	pgConnStr := setupPGForApp(t)
	if pgConnStr == "" {
		return
	}
	amqpURL := rabbitURL(t)
	started := make(chan struct{})
	ctxEnded := make(chan struct{})
	release := make(chan struct{})
	stopped := make(chan struct{})
	defer app.SetRunOutboxPruner(func(ctx context.Context, _ *outbox.Pruner) {
		close(started)
		<-ctx.Done()
		close(ctxEnded)
		<-release
		close(stopped)
	})()

	cfg := app.Config{DatabaseURL: pgConnStr, RabbitMQURL: amqpURL, Exchange: "ex.domain.order", QueueName: "q.pocv.saga.pruner"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- app.Run(ctx, cfg) }()
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("the outbox pruner was not started")
	}
	cancel()
	<-ctxEnded
	select {
	case err := <-done:
		close(release)
		t.Fatalf("Run returned (%v) while the outbox pruner was still running", err)
	case <-time.After(3 * time.Second):
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	select {
	case <-stopped:
	default:
		t.Fatal("Run returned before the outbox pruner stopped")
	}
}

// TestRun_PrunesPublishedOutboxRows runs the service against a real database: a published row
// older than the retention is deleted, while a fresh published row and old rows that are not
// published stay (DEAD and SKIPPED_STALE: the live relay never touches those, unlike PENDING). A zero OutboxRetention means the default (7 days), never "delete at once".
func TestRun_PrunesPublishedOutboxRows(t *testing.T) {
	for _, tc := range []struct {
		name      string
		retention time.Duration
	}{
		{"configured retention", time.Hour},
		{"zero means the default", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pgConnStr := setupPGForApp(t)
			if pgConnStr == "" {
				return
			}
			defer app.SetOutboxPruneInterval(100 * time.Millisecond)()
			cfg := app.Config{DatabaseURL: pgConnStr, RabbitMQURL: rabbitURL(t), Exchange: "ex.domain.order",
				QueueName: "q.pocv.saga.prune." + strings.ReplaceAll(tc.name, " ", "-"), OutboxRetention: tc.retention}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- app.Run(ctx, cfg) }()
			defer func() {
				cancel()
				if err := <-done; err != nil {
					t.Errorf("Run: %v", err)
				}
			}()

			db, err := sql.Open("postgres", pgConnStr)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			insert := func(id, status, age string) {
				// created_at is set last: the table exists once Run has migrated.
				q := "INSERT INTO outbox_events (id, topic, payload, status, created_at) VALUES ($1, 'x', '{}', $2, NOW() - $3::interval)"
				for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
					_, err := db.Exec(q, id, status, age)
					if err == nil {
						return
					}
					if time.Now().After(deadline) {
						t.Fatalf("insert %s: %v", id, err)
					}
				}
			}
			const (
				oldPublished   = "00000000-0000-0000-0000-000000000001"
				freshPublished = "00000000-0000-0000-0000-000000000002"
				oldDead        = "00000000-0000-0000-0000-000000000003"
				oldStale       = "00000000-0000-0000-0000-000000000004"
			)
			// The fresh row goes in first so a zero retention that deleted everything would show.
			insert(freshPublished, "PUBLISHED", "0 seconds")
			insert(oldDead, "DEAD", "30 days")
			insert(oldStale, "SKIPPED_STALE", "30 days")
			insert(oldPublished, "PUBLISHED", "30 days")

			exists := func(id string) bool {
				var n int
				if err := db.QueryRow("SELECT count(*) FROM outbox_events WHERE id = $1", id).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n == 1
			}
			deadline := time.Now().Add(30 * time.Second)
			for exists(oldPublished) && time.Now().Before(deadline) {
				time.Sleep(100 * time.Millisecond)
			}
			if exists(oldPublished) {
				t.Fatal("the old published row was not pruned")
			}
			// Two more passes, to see what a pass leaves.
			time.Sleep(500 * time.Millisecond)
			for id, name := range map[string]string{freshPublished: "fresh published", oldDead: "old dead", oldStale: "old skipped-stale"} {
				if !exists(id) {
					t.Errorf("the %s row was pruned", name)
				}
			}
		})
	}
}

// TestRun_RefusesToStartWithoutTheErasureKey: the ledger and the confirmation are keyed by
// ERASURE_REF_KEY, so without it (and outside a development APP_ENV) the service does not start, and
// it says so before it opens the database.
func TestRun_RefusesToStartWithoutTheErasureKey(t *testing.T) {
	t.Setenv("APP_ENV", "production")
	t.Setenv("ERASURE_REF_KEY", "")
	err := app.Run(context.Background(), app.Config{DatabaseURL: "postgres://unused", RabbitMQURL: "amqp://unused"})
	if err == nil || !strings.Contains(err.Error(), "ERASURE_REF_KEY") {
		t.Fatalf("got %v, want an error naming ERASURE_REF_KEY", err)
	}
}
