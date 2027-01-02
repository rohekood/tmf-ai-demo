package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"tmf/pkg/health"
	"tmf/pkg/outbox"
	"tmf/pkg/porttest"
	"tmf/pkg/rabbitmq"
	"tmf/pkg/rabbitmq/rabbittest"

	"github.com/alicebob/miniredis/v2"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	tcrabbit "github.com/testcontainers/testcontainers-go/modules/rabbitmq"
	"github.com/testcontainers/testcontainers-go/wait"
)

var (
	pgOnce   sync.Once
	pgAdmin  string
	pgErr    error
	pgC      *tcpostgres.PostgresContainer
	rmqOnce  sync.Once
	rmqURL   string
	rmqErr   error
	rmqC     *tcrabbit.RabbitMQContainer
	dbSerial atomic.Int32
)

// TestMain runs the tests from the service root (migrations are loaded from a
// relative path) and terminates the shared containers before exiting.
func TestMain(m *testing.M) {
	if err := os.Chdir("../.."); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	// Tests ask for a kernel-assigned probe port with porttest.Sentinel, a valid HTTP_PORT, which
	// the bind turns into port 0.
	realListen := listenProbes
	listenProbes = func(addr string, h http.Handler) (*health.Server, error) {
		return realListen(porttest.Rewrite(addr), h)
	}
	code := m.Run()
	if pgC != nil {
		_ = pgC.Terminate(context.Background())
	}
	if rmqC != nil {
		_ = rmqC.Terminate(context.Background())
	}
	os.Exit(code)
}

// newDB creates an empty database on the shared Postgres and returns its URL.
// Without a container runtime the tests fail (they are not skipped).
func newDB(t *testing.T) string {
	t.Helper()
	pgOnce.Do(func() {
		ctx := context.Background()
		c, err := tcpostgres.Run(ctx, "postgres:15",
			tcpostgres.WithDatabase("postgres"),
			tcpostgres.WithUsername("postgres"),
			tcpostgres.WithPassword("password"),
			testcontainers.WithWaitStrategy(
				wait.ForLog("database system is ready to accept connections").
					WithOccurrence(2).
					WithStartupTimeout(90*time.Second)),
		)
		if c != nil {
			pgC = c
		}
		if err != nil {
			pgErr = err
			return
		}
		pgAdmin, pgErr = c.ConnectionString(ctx, "sslmode=disable")
	})
	if pgErr != nil {
		t.Fatalf("cannot start postgres: %v", pgErr)
	}
	admin, err := sql.Open("postgres", pgAdmin)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.Close() }()
	name := fmt.Sprintf("qual_%d", dbSerial.Add(1))
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	u, err := pgC.ConnectionString(context.Background(), "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	// The connection string ends in /postgres?sslmode=disable.
	return u[:len(u)-len("postgres?sslmode=disable")] + name + "?sslmode=disable"
}

// brokerReadyTimeout bounds how long the shared broker may take to accept its first AMQP
// handshake after the container reports started.
const brokerReadyTimeout = time.Minute

// awaitBroker polls a real AMQP handshake until it succeeds or the deadline passes. The
// container's log-based wait strategy can report ready before the AMQP listener completes a
// handshake on a loaded CI runner, and the shared start-up result is cached, so one early
// failed dial would fail every test that uses the broker.
func awaitBroker(url string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		conn, e := amqp.Dial(url)
		if e == nil {
			return conn.Close()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("broker not accepting AMQP connections after %s: %w", timeout, e)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func rabbitURL(t *testing.T) string {
	t.Helper()
	rmqOnce.Do(func() {
		ctx := context.Background()
		c, err := tcrabbit.Run(ctx, "rabbitmq:3.12-management",
			tcrabbit.WithAdminUsername("guest"), tcrabbit.WithAdminPassword("guest"))
		if c != nil {
			rmqC = c
		}
		if err != nil {
			rmqErr = err
			return
		}
		rmqURL, rmqErr = c.AmqpURL(ctx)
		if rmqErr == nil {
			if e := awaitBroker(rmqURL, brokerReadyTimeout); e != nil {
				rmqErr = fmt.Errorf("rabbitmq container started but the broker is not ready: %w", e)
			}
		}
	})
	if rmqErr != nil {
		t.Fatalf("cannot start rabbitmq: %v", rmqErr)
	}
	return rmqURL
}

// env reads the variables of m; the probe server binds a free port unless a test names one, so
// tests never fight over the default port.
func env(m map[string]string) func(string) string {
	return func(k string) string {
		if v, ok := m[k]; ok {
			return v
		}
		if k == "HTTP_PORT" {
			return porttest.Sentinel
		}
		return ""
	}
}

// boundProbePort makes the next run report the port its probe server bound. Tests start run with
// HTTP_PORT=porttest.Sentinel, which TestMain maps to port 0 at the bind, so the kernel assigns
// the port at the one bind the service performs. The returned func waits for that port.
func boundProbePort(t *testing.T) func() string {
	t.Helper()
	bound := porttest.NewBound()
	old := listenProbes
	listenProbes = func(addr string, h http.Handler) (*health.Server, error) {
		srv, err := old(addr, h)
		if err == nil {
			bound.Record(srv.Addr())
		}
		return srv, err
	}
	t.Cleanup(func() { listenProbes = old })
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

func TestPortOf(t *testing.T) {
	// Unset and set-but-empty both mean the default, as in every service.
	if got, err := portOf(func(string) string { return "" }); err != nil || got != defaultHealthPort {
		t.Fatalf("default: got %q, %v", got, err)
	}
	for _, ok := range []string{"1", "9090", "65535"} {
		if got, err := portOf(func(string) string { return ok }); err != nil || got != ok {
			t.Fatalf("HTTP_PORT=%q: got %q, %v", ok, got, err)
		}
	}
}

func TestPortOf_RejectsInvalidPorts(t *testing.T) {
	for _, bad := range []string{"0", "-1", "65536", "99999", "http", "80.5", " 80"} {
		if _, err := portOf(func(string) string { return bad }); err == nil || !strings.Contains(err.Error(), "invalid HTTP_PORT") {
			t.Errorf("HTTP_PORT=%q: expected an invalid port error, got %v", bad, err)
		}
	}
}

// An invalid port fails startup before anything is dialed.
func TestRun_RejectsAnInvalidHealthPortBeforeConnecting(t *testing.T) {
	err := run(context.Background(), func(k string) string {
		if k == "HTTP_PORT" {
			return "0"
		}
		t.Errorf("read %s before the port was validated", k)
		return ""
	})
	if err == nil || !strings.Contains(err.Error(), "invalid HTTP_PORT") {
		t.Fatalf("got %v, want an invalid HTTP_PORT error", err)
	}
}

type fakePublisher struct{ closed atomic.Int32 }

func (*fakePublisher) Publish(context.Context, string, string, any) error        { return nil }
func (*fakePublisher) PublishToQueue(context.Context, string, string, any) error { return nil }
func (*fakePublisher) DeclareTopicExchange(string, bool, bool, bool, bool) error { return nil }
func (f *fakePublisher) Close() error                                            { f.closed.Add(1); return nil }

type fakeRPC struct{ closed atomic.Int32 }

func (*fakeRPC) Request(context.Context, string, any) ([]byte, error) { return nil, nil }
func (f *fakeRPC) Close() error                                       { f.closed.Add(1); return nil }

type fakeConsumer struct {
	subscribeErr error
	subscribed   atomic.Int32
	closed       atomic.Int32
	key          string
	handler      rabbitmq.ConsumerHandler
}

func (f *fakeConsumer) Subscribe(key string, h rabbitmq.ConsumerHandler) error {
	if f.subscribeErr != nil {
		return f.subscribeErr
	}
	f.key, f.handler = key, h
	f.subscribed.Add(1)
	return nil
}
func (f *fakeConsumer) Close() error { f.closed.Add(1); return nil }

// fakes records the constructor calls made by run.
type fakes struct {
	mu        sync.Mutex
	pub       *fakePublisher
	rpcs      []*fakeRPC
	consumers []*fakeConsumer

	pubErr          error
	rpcFailAt       int // 1-based call that fails, 0 = none
	consumerFailAt  int
	cmdSubscribeErr error
	rpcSubscribeErr error
	erasureSubErr   error
	pubURL          string
}

var defaultNewRPCClient = newRPCClient

var errBoom = errors.New("boom")

// install swaps every infrastructure constructor for a fake.
func (f *fakes) install(t *testing.T) {
	t.Helper()
	oldPub, oldRPC, oldCons, oldDial := newPublisher, newRPCClient, newConsumerFunc, dialRabbit
	t.Cleanup(func() { newPublisher, newRPCClient, newConsumerFunc, dialRabbit = oldPub, oldRPC, oldCons, oldDial })
	// The consumers' connection is a real one (the supervisor needs an *amqp.Connection); the
	// consumers built on it are fakes.
	// The URL is resolved here, on the test goroutine: resolving it inside dialRabbit would start
	// the broker container on run's goroutine, where a failure (t.Fatalf -> runtime.Goexit) ends
	// that goroutine without run ever returning, and a test waiting for run hangs.
	brokerURL := rabbitURL(t)
	dialRabbit = func(string) (*amqp.Connection, error) { return amqp.Dial(brokerURL) }
	f.pub = &fakePublisher{}
	newPublisher = func(url string) (rabbitmq.Publisher, error) {
		f.pubURL = url
		if f.pubErr != nil {
			return nil, f.pubErr
		}
		return f.pub, nil
	}
	newRPCClient = func(string, ...rabbitmq.RPCClientOption) (rpcClient, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.rpcFailAt == len(f.rpcs)+1 {
			f.rpcs = append(f.rpcs, nil)
			return nil, errBoom
		}
		c := &fakeRPC{}
		f.rpcs = append(f.rpcs, c)
		return c, nil
	}
	newConsumerFunc = func(_ *amqp.Connection, _, queue string, _ ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.consumerFailAt == len(f.consumers)+1 {
			f.consumers = append(f.consumers, nil)
			return nil, errBoom
		}
		c := &fakeConsumer{}
		switch queue {
		case "q.qual.command":
			c.subscribeErr = f.cmdSubscribeErr
		case "q.qual.rpc":
			c.subscribeErr = f.rpcSubscribeErr
		case erasureQueueName:
			c.subscribeErr = f.erasureSubErr
		}
		f.consumers = append(f.consumers, c)
		return c, nil
	}
}

// ready reports whether run has subscribed both consumers.
func (f *fakes) ready() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.consumers) == 2 && f.consumers[1].subscribed.Load() > 0
}

func cancelAfterReady(cancel context.CancelFunc, f *fakes) {
	go func() {
		for !f.ready() {
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
	}()
}

func TestRun_WithRealInfrastructure(t *testing.T) {
	mr := miniredis.RunT(t)
	url := rabbitURL(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	getEnv := env(map[string]string{
		"POSTGRES_URL": newDB(t),
		"RABBITMQ_URL": url,
		"REDIS_ADDR":   mr.Addr(),
	})
	done := make(chan error, 1)
	go func() { done <- run(ctx, getEnv) }()

	// The service is ready once its command queue exists on the broker.
	conn, err := amqp.Dial(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	deadline := time.Now().Add(60 * time.Second)
	for {
		ch, err := conn.Channel()
		if err != nil {
			t.Fatal(err)
		}
		_, err = ch.QueueDeclarePassive("q.qual.rpc", true, false, false, false, nil)
		if err == nil {
			_ = ch.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("q.qual.rpc never appeared: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("expected nil, got %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("run did not return after cancel")
	}
}

// Two services started on the default (free) probe port must coexist: this is what lets the
// packages' tests, which run concurrently, each start the real server.
func TestRun_TwoInstancesCoexistOnFreeProbePorts(t *testing.T) {
	f := &fakes{}
	f.install(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		getEnv := env(map[string]string{"POSTGRES_URL": newDB(t), "REDIS_ADDR": "127.0.0.1:1"})
		go func() { errs <- run(ctx, getEnv) }()
	}

	// Both instances subscribe both of their consumers, so neither failed to bind its probes.
	for {
		f.mu.Lock()
		n := 0
		for _, c := range f.consumers {
			if c != nil && c.subscribed.Load() > 0 {
				n++
			}
		}
		f.mu.Unlock()
		if n == 4 {
			break
		}
		select {
		case err := <-errs:
			t.Fatalf("an instance stopped early: %v", err)
		case <-ctx.Done():
			t.Fatal("both instances never became ready")
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("run returned %v", err)
		}
	}
}

func TestRun_ContinuesWithoutRedis(t *testing.T) {
	f := &fakes{}
	f.install(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelAfterReady(cancel, f)

	err := run(ctx, env(map[string]string{
		"POSTGRES_URL": newDB(t),
		"REDIS_ADDR":   "127.0.0.1:1",
	}))
	if err != nil {
		t.Fatalf("expected nil, got %v", err)
	}
	if f.pub.closed.Load() != 1 {
		t.Fatalf("publisher not closed")
	}
	for i, c := range f.consumers {
		if c.closed.Load() != 1 {
			t.Fatalf("consumer %d not closed", i)
		}
	}
	for i, c := range f.rpcs {
		if c.closed.Load() != 1 {
			t.Fatalf("rpc client %d not closed", i)
		}
	}
	if len(f.rpcs) != 2 || len(f.consumers) != 2 {
		t.Fatalf("expected 2 rpc clients and 2 consumers, got %d and %d", len(f.rpcs), len(f.consumers))
	}
}

// run starts the pruner of published outbox rows and waits for it to stop before returning.
func TestRun_StartsAndStopsTheOutboxPruner(t *testing.T) {
	f := &fakes{}
	f.install(t)
	started, stopped := make(chan struct{}), make(chan struct{})
	old := runOutboxPruner
	runOutboxPruner = func(ctx context.Context, _ *outbox.Pruner) {
		close(started)
		<-ctx.Done()
		close(stopped)
	}
	t.Cleanup(func() { runOutboxPruner = old })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, env(map[string]string{"POSTGRES_URL": newDB(t), "REDIS_ADDR": "127.0.0.1:1"}))
	}()

	select {
	case <-started:
	case <-time.After(60 * time.Second):
		t.Fatal("the pruner did not start")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("run did not return after the context was cancelled")
	}
	select {
	case <-stopped:
	default:
		t.Fatal("run returned before the pruner stopped")
	}
}

// With the real pruner and a short retention, run deletes a PUBLISHED row older than it and keeps
// a fresh one.
func TestRun_PrunesPublishedOutboxRows(t *testing.T) {
	f := &fakes{}
	f.install(t)
	oldInterval := outboxPruneInterval
	outboxPruneInterval = 100 * time.Millisecond
	t.Cleanup(func() { outboxPruneInterval = oldInterval })
	url := newDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, env(map[string]string{"POSTGRES_URL": url, "REDIS_ADDR": "127.0.0.1:1", "QUALIFICATION_OUTBOX_RETENTION": "1h"}))
	}()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("run: %v", err)
			}
		case <-time.After(60 * time.Second):
			t.Error("run did not return after the context was cancelled")
		}
	}()

	db, err := sql.Open("postgres", url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	insert := func(id, age string) {
		// The service migrates as it starts, so the insert is retried until the table exists.
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			_, err := db.Exec(`INSERT INTO outbox_events (id, routing_key, payload, status, created_at)
				VALUES ($1, 'x', '{}', 'PUBLISHED', NOW() - $2::interval)`, id, age)
			if err == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("insert %s: %v", id, err)
			}
		}
	}
	const oldID, freshID = "00000000-0000-0000-0000-0000000000c1", "00000000-0000-0000-0000-0000000000c2"
	insert(freshID, "0 seconds")
	insert(oldID, "30 days")
	count := func(id string) (n int) {
		if err := db.QueryRow(`SELECT count(*) FROM outbox_events WHERE id = $1`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	deadline := time.Now().Add(30 * time.Second)
	for count(oldID) != 0 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if count(oldID) != 0 {
		t.Fatal("the old published row was not pruned")
	}
	if count(freshID) != 1 {
		t.Fatal("the fresh published row was pruned")
	}
}

// TestRun_DefaultRedisAddr runs without REDIS_ADDR: the service falls back to
// localhost:6379 and starts whether or not a cache answers there.
func TestRun_DefaultRedisAddr(t *testing.T) {
	f := &fakes{}
	f.install(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelAfterReady(cancel, f)

	if err := run(ctx, env(map[string]string{"POSTGRES_URL": newDB(t)})); err != nil {
		t.Fatalf("expected nil, got %v", err)
	}
}

// TestDefaultRPCClientFailsWithoutBroker covers the production constructor
// behind the newRPCClient seam: a failed dial yields a nil client and the error.
func TestDefaultRPCClientFailsWithoutBroker(t *testing.T) {
	c, err := defaultNewRPCClient("amqp://guest:guest@127.0.0.1:1/")
	if err == nil || c != nil {
		t.Fatalf("expected nil client and an error, got %v, %v", c, err)
	}
}

func TestRun_DefaultsWhenEnvUnset(t *testing.T) {
	f := &fakes{pubErr: errBoom}
	f.install(t)

	err := run(context.Background(), env(nil))
	if !errors.Is(err, errBoom) {
		t.Fatalf("expected boom, got %v", err)
	}
	if f.pubURL != "amqp://guest:guest@localhost:5672/" {
		t.Fatalf("default rabbit url = %q", f.pubURL)
	}

	// With a working publisher the default POSTGRES_URL is used; the
	// migrations source is made unreachable so nothing connects to it.
	f.pubErr = nil
	t.Chdir(t.TempDir())
	err = run(context.Background(), env(nil))
	if err == nil {
		t.Fatal("expected a migration error")
	}
	if f.pub.closed.Load() != 1 {
		t.Fatal("publisher not closed on error")
	}
}

func TestRun_Errors(t *testing.T) {
	type tc struct {
		name  string
		setup func(t *testing.T, f *fakes, vars map[string]string)
		want  string
	}
	cases := []tc{
		{"rabbit dial", func(t *testing.T, _ *fakes, _ map[string]string) {
			dialRabbit = func(string) (*amqp.Connection, error) { return nil, errBoom }
		}, "failed to connect to RabbitMQ"},
		{"publisher", func(_ *testing.T, f *fakes, _ map[string]string) { f.pubErr = errBoom }, "failed to create Publisher"},
		{"outbox retention not a duration", func(_ *testing.T, _ *fakes, v map[string]string) {
			v["QUALIFICATION_OUTBOX_RETENTION"] = "soon"
		}, "QUALIFICATION_OUTBOX_RETENTION"},
		{"outbox retention not positive", func(_ *testing.T, _ *fakes, v map[string]string) {
			v["QUALIFICATION_OUTBOX_RETENTION"] = "0s"
		}, "QUALIFICATION_OUTBOX_RETENTION"},
		{"migrations database unreachable", func(_ *testing.T, _ *fakes, v map[string]string) {
			v["POSTGRES_URL"] = "postgres://u:p@127.0.0.1:1/db?sslmode=disable"
		}, "failed to create migration instance"},
		{"migrations source missing", func(t *testing.T, _ *fakes, _ map[string]string) { t.Chdir(t.TempDir()) },
			"failed to create migration instance"},
		{"migrations dirty", func(t *testing.T, _ *fakes, v map[string]string) {
			db, err := sql.Open("postgres", v["POSTGRES_URL"])
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			if _, err := db.Exec("CREATE TABLE schema_migrations (version bigint NOT NULL PRIMARY KEY, dirty boolean NOT NULL)"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("INSERT INTO schema_migrations VALUES (1, true)"); err != nil {
				t.Fatal(err)
			}
		}, "failed to run migrations"},
		{"sql open", func(t *testing.T, _ *fakes, _ map[string]string) {
			old := sqlOpen
			sqlOpen = func(string, string) (*sql.DB, error) { return nil, errBoom }
			t.Cleanup(func() { sqlOpen = old })
		}, "failed to connect to database"},
		{"ping", func(t *testing.T, _ *fakes, _ map[string]string) {
			old := sqlOpen
			sqlOpen = func(driver, _ string) (*sql.DB, error) {
				return sql.Open(driver, "postgres://u:p@127.0.0.1:1/db?sslmode=disable")
			}
			t.Cleanup(func() { sqlOpen = old })
		}, "failed to ping database"},
		{"db pool setting invalid", func(_ *testing.T, _ *fakes, v map[string]string) {
			v["DB_MAX_OPEN_CONNS"] = "1"
		}, "invalid DB_MAX_OPEN_CONNS"},
		{"gis rpc client", func(_ *testing.T, f *fakes, _ map[string]string) { f.rpcFailAt = 1 }, "failed to create RPC client"},
		{"catalog rpc client", func(_ *testing.T, f *fakes, _ map[string]string) { f.rpcFailAt = 2 }, "failed to create catalog pricing RPC client"},
		{"command consumer", func(_ *testing.T, f *fakes, _ map[string]string) { f.consumerFailAt = 1 }, "failed to create command Consumer"},
		{"command subscribe", func(_ *testing.T, f *fakes, _ map[string]string) { f.cmdSubscribeErr = errBoom }, "failed to subscribe command"},
		{"rpc consumer", func(_ *testing.T, f *fakes, _ map[string]string) { f.consumerFailAt = 2 }, "failed to create RPC Consumer"},
		{"rpc bind", func(_ *testing.T, f *fakes, _ map[string]string) { f.rpcSubscribeErr = errBoom }, "failed to bind RPC handlers"},
		{"erasure keys missing", func(_ *testing.T, _ *fakes, v map[string]string) {
			v[erasureQueueEnv] = erasureQueueName
		}, "ERASURE_REF_KEY"},
		{"erasure consumer", func(_ *testing.T, f *fakes, v map[string]string) {
			v[erasureQueueEnv], v["APP_ENV"], f.consumerFailAt = erasureQueueName, "test", 3
		}, "failed to create erasure Consumer"},
		{"erasure subscribe", func(_ *testing.T, f *fakes, v map[string]string) {
			v[erasureQueueEnv], v["APP_ENV"], f.erasureSubErr = erasureQueueName, "test", errBoom
		}, "failed to subscribe erasure"},
		{"health port taken", func(t *testing.T, _ *fakes, v map[string]string) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ln.Close() })
			_, v["HTTP_PORT"], _ = net.SplitHostPort(ln.Addr().String())
		}, "failed to start health server"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := &fakes{}
			f.install(t)
			vars := map[string]string{"POSTGRES_URL": newDB(t), "REDIS_ADDR": "127.0.0.1:1"}
			c.setup(t, f, vars)

			err := run(context.Background(), env(vars))
			if err == nil || !contains(err.Error(), c.want) {
				t.Fatalf("expected error containing %q, got %v", c.want, err)
			}
			// Everything opened before the failure is closed again.
			for _, rc := range f.rpcs {
				if rc != nil && rc.closed.Load() != 1 {
					t.Fatal("rpc client leaked")
				}
			}
			for _, cc := range f.consumers {
				if cc != nil && cc.closed.Load() != 1 {
					t.Fatal("consumer leaked")
				}
			}
		})
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func swapExit(t *testing.T) *[]int {
	t.Helper()
	var codes []int
	old := osExit
	osExit = func(c int) { codes = append(codes, c) }
	t.Cleanup(func() { osExit = old })
	return &codes
}

func TestMain_ExitsNonZeroOnFailure(t *testing.T) {
	codes := swapExit(t)
	f := &fakes{pubErr: errBoom}
	f.install(t)
	// No HTTP_PORT: the failure (the publisher) happens before the probe server would bind, so
	// the port is never used.

	main()

	if len(*codes) != 1 || (*codes)[0] != 1 {
		t.Fatalf("expected exit(1), got %v", *codes)
	}
}

// signalWhenReady polls ready every 10ms and calls send once it reports true.
// It gives up without sending when ctx ends (test over or timed out) or done is
// closed (main returned early, e.g. broker not ready).
func signalWhenReady(ctx context.Context, done <-chan struct{}, ready func() bool, send func()) {
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for !ready() {
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case <-tick.C:
		}
	}
	send()
}

func TestSignalWhenReady(t *testing.T) {
	t.Run("sends once ready", func(t *testing.T) {
		var polls, sent int
		signalWhenReady(context.Background(), make(chan struct{}), func() bool { polls++; return polls > 2 }, func() { sent++ })
		if sent != 1 {
			t.Fatalf("sent = %d, want 1", sent)
		}
	})
	t.Run("stops without sending when main returned early", func(t *testing.T) {
		done := make(chan struct{})
		close(done)
		sent := false
		signalWhenReady(context.Background(), done, func() bool { return false }, func() { sent = true })
		if sent {
			t.Fatal("signal sent although main had returned")
		}
	})
	t.Run("stops without sending when the context ends", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		sent := false
		signalWhenReady(ctx, make(chan struct{}), func() bool { return false }, func() { sent = true })
		if sent {
			t.Fatal("signal sent after the context ended")
		}
	})
}

func TestMain_StopsOnSigterm(t *testing.T) {
	codes := swapExit(t)
	f := &fakes{}
	f.install(t)
	t.Setenv("POSTGRES_URL", newDB(t))
	t.Setenv("REDIS_ADDR", "127.0.0.1:1")
	t.Setenv("HTTP_PORT", porttest.Sentinel) // a kernel-assigned port, never the default 8080

	// Keep the test process alive whatever the timing of the signal: the
	// guard is registered for the whole test and the signaller below always
	// stops (and is waited for) before the guard is released, so a SIGTERM is
	// only ever sent while it is registered.
	guard := make(chan os.Signal, 1)
	signal.Notify(guard, syscall.SIGTERM)
	defer signal.Stop(guard)

	done := make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	signalled := make(chan struct{})
	defer func() { cancel(); <-signalled }() // runs before signal.Stop

	go func() {
		defer close(signalled)
		signalWhenReady(ctx, done, f.ready, func() { _ = syscall.Kill(os.Getpid(), syscall.SIGTERM) })
	}()

	go func() { main(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("main did not return after SIGTERM")
	}
	if len(*codes) != 0 {
		t.Fatalf("expected no exit, got %v", *codes)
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
// must keep working afterwards, not just stay up: the command and RPC consumers are rebuilt on
// the reconnected connection (each queue has a consumer again) and the publisher redials (the
// RPC reply, which goes through it, is published again). Runs against a broker this test owns:
// close_all_connections drops every client connection on it.
func TestRun_ResumesConsumingAndPublishingAfterBrokerConnectionLoss(t *testing.T) {
	ctx := context.Background()
	rmq, err := tcrabbit.Run(ctx, "rabbitmq:3.12-management",
		tcrabbit.WithAdminUsername("guest"), tcrabbit.WithAdminPassword("guest"))
	if err != nil {
		t.Fatalf("cannot start rabbitmq: %v", err)
	}
	t.Cleanup(func() { _ = rmq.Terminate(ctx) })
	url, err := rmq.AmqpURL(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := awaitBroker(url, brokerReadyTimeout); err != nil {
		t.Fatalf("rabbitmq container started but the broker is not ready: %v", err)
	}

	oldDelay := rabbitRetryDelay
	// Long enough that the readiness check can observe the reconnect window.
	rabbitRetryDelay = 750 * time.Millisecond
	t.Cleanup(func() { rabbitRetryDelay = oldDelay })

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	probePort := boundProbePort(t)
	getEnv := env(map[string]string{"POSTGRES_URL": newDB(t), "RABBITMQ_URL": url, "REDIS_ADDR": "127.0.0.1:1", "HTTP_PORT": porttest.Sentinel})
	done := make(chan error, 1)
	go func() { done <- run(runCtx, getEnv) }()
	port := probePort()

	probe, err := amqp.Dial(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = probe.Close() }()

	// consumers reports the number of consumers on a queue, -1 while it does not exist yet.
	consumers := func(queue string) int {
		ch, err := probe.Channel()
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
		for consumers("q.qual.command") != 1 || consumers("q.qual.rpc") != 1 {
			if time.Now().After(deadline) {
				t.Fatal("the command and rpc queues never had a consumer")
			}
			time.Sleep(100 * time.Millisecond)
		}
	}

	// roundTrip asks the RPC consumer for an unknown session; the error envelope is published
	// through the service's publisher, so a reply proves consume and publish.
	roundTrip := func() {
		t.Helper()
		ch, err := probe.Channel()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ch.Close() }()
		q, err := ch.QueueDeclare("", false, true, true, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		replies, err := ch.Consume(q.Name, "", true, true, false, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		deadline := time.After(60 * time.Second)
		retry := time.NewTicker(time.Second)
		defer retry.Stop()
		send := func() {
			err := ch.PublishWithContext(ctx, "ex.domain.market", "query.qual.session.get", false, false, amqp.Publishing{
				ContentType: "application/json", ReplyTo: q.Name, CorrelationId: "rpc",
				Body: []byte(`{"sessionId":"does-not-exist"}`),
			})
			if err != nil {
				t.Fatal(err)
			}
		}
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
	// The management API reports connections with a delay.
	var names []string
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		names = brokerConnectionNames(t, rmq)
		if slices.Contains(names, connectionName) && slices.Contains(names, publisherConnectionName) && slices.Contains(names, gisRPCConnectionName) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("connection names not listed on the broker (got %v)", names)
		}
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
	// The probe was dropped as well.
	probe, err = amqp.Dial(url)
	for err != nil {
		time.Sleep(100 * time.Millisecond)
		probe, err = amqp.Dial(url)
	}
	defer func() { _ = probe.Close() }()

	waitConsumers()
	roundTrip()
	waitProbe(t, port, "/readyz", http.StatusOK)

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("expected nil, got %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("run did not stop after the context was cancelled")
	}
}

func TestAwaitBroker_TimesOutWhenUnreachable(t *testing.T) {
	err := awaitBroker("amqp://guest:guest@127.0.0.1:1/", 0)
	if err == nil || !strings.Contains(err.Error(), "not accepting AMQP connections") {
		t.Fatalf("want a broker-not-ready error, got %v", err)
	}
}
