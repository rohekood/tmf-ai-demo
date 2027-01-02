package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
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

	"tmf/pkg/health"
	"tmf/pkg/outbox"
	"tmf/pkg/porttest"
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
	if err = awaitBroker(amqpURL, brokerReadyTimeout); err != nil {
		fmt.Fprintf(os.Stderr, "rabbitmq container started but the broker is not ready: %v\n", err)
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
	// The probe server binds a kernel-assigned port (see kernelAssignedPort), so tests never
	// fight over the default port.
	t.Setenv("HTTP_PORT", testProbePort)
	origListen := listenProbes
	t.Cleanup(func() { listenProbes = origListen })
	listenProbes = kernelAssignedPort(listenProbes)

	migrations, err := filepath.Abs("../../internal/adapter/repository/migrations")
	require.NoError(t, err)

	origDial, origDelay, origMig := dialRabbit, rabbitRetryDelay, migrationsSource
	origPub, origCons, origExit := newSharedPublisher, newConsumerFunc, exit
	origPruner, origInterval := runOutboxPruner, outboxPruneInterval
	t.Cleanup(func() {
		dialRabbit, rabbitRetryDelay, migrationsSource = origDial, origDelay, origMig
		newSharedPublisher, newConsumerFunc, exit = origPub, origCons, origExit
		runOutboxPruner, outboxPruneInterval = origPruner, origInterval
	})
	migrationsSource = "file://" + migrations
	rabbitRetryDelay = time.Millisecond
}

// testProbePort is the HTTP_PORT value tests use to ask for a kernel-assigned port: a valid port,
// because configuration never admits 0, that the bind turns into port 0 (porttest.Rewrite).
const testProbePort = porttest.Sentinel

// kernelAssignedPort wraps the probe-server bind so the address ":"+testProbePort binds port 0.
func kernelAssignedPort(listen func(string, http.Handler) (*health.Server, error)) func(string, http.Handler) (*health.Server, error) {
	return func(addr string, h http.Handler) (*health.Server, error) {
		return listen(porttest.Rewrite(addr), h)
	}
}

// boundProbePort makes the next run report the port its probe server bound; the kernel assigns it
// at the one bind the service performs. The returned func waits for that port.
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

func waitProbe(t *testing.T, port, path string, want int) {
	t.Helper()
	require.Eventually(t, func() bool { return probeStatus(port, path) == want }, 60*time.Second, 10*time.Millisecond,
		"GET %s never answered %d", path, want)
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

func TestHealthPort(t *testing.T) {
	t.Setenv("HTTP_PORT", "")
	p, err := healthPort()
	require.NoError(t, err)
	assert.Equal(t, defaultHealthPort, p)
	for _, ok := range []string{"1", "9090", "65535"} {
		t.Setenv("HTTP_PORT", ok)
		p, err = healthPort()
		require.NoError(t, err, ok)
		assert.Equal(t, ok, p)
	}
	for _, bad := range []string{"0", "-1", "65536", "99999", "http", "80.5", " 80"} {
		t.Setenv("HTTP_PORT", bad)
		_, err = healthPort()
		require.Error(t, err, bad)
		assert.Contains(t, err.Error(), "invalid HTTP_PORT")
	}
}

func TestRun_StartsServesAndShutsDownOnContextCancel(t *testing.T) {
	useInfra(t)
	logger, logs := newLogger()

	// The first dial fails, so the retry loop must back off and dial again.
	dials := 0
	dialRabbit = func(url string) (*amqp.Connection, error) {
		dials++
		if dials == 1 {
			return nil, errors.New("broker not ready")
		}
		return amqp.Dial(url)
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

	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("run did not return after context cancel")
	}
	assert.Contains(t, logs.String(), "Shutting down...")
}

// run starts the pruner of published outbox rows and waits for it to stop before returning.
func TestRun_StartsAndStopsTheOutboxPruner(t *testing.T) {
	useInfra(t)
	logger, _ := newLogger()
	started, stopped := make(chan struct{}), make(chan struct{})
	runOutboxPruner = func(ctx context.Context, _ *outbox.Pruner) {
		close(started)
		<-ctx.Done()
		close(stopped)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, logger) }()

	select {
	case <-started:
	case <-time.After(60 * time.Second):
		t.Fatal("the pruner did not start")
	}
	cancel()
	require.NoError(t, <-done)
	select {
	case <-stopped:
	default:
		t.Fatal("run returned before the pruner stopped")
	}
}

// With the real pruner, run deletes a published row older than the configured retention and keeps
// a fresh one.
func TestRun_PrunesPublishedOutboxRows(t *testing.T) {
	useInfra(t)
	t.Setenv("PRODUCT_CATALOG_MANAGEMENT_OUTBOX_RETENTION", "1h")
	outboxPruneInterval = 100 * time.Millisecond
	logger, logs := newLogger()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, logger) }()
	require.Eventually(t, func() bool {
		return strings.Contains(logs.String(), "Product Catalog Management Service Started")
	}, 60*time.Second, 100*time.Millisecond)

	db, err := gorm.Open(postgres.Open(pgURL), &gorm.Config{})
	require.NoError(t, err)
	insert := func(id, age string) {
		require.NoError(t, db.Exec("INSERT INTO outbox_events (id, routing_key, payload, status, created_at) VALUES (?, 'x', '{}', 'PUBLISHED', NOW() - ?::interval)", id, age).Error)
	}
	const oldID, freshID = "00000000-0000-0000-0000-0000000000a1", "00000000-0000-0000-0000-0000000000a2"
	insert(freshID, "0 seconds")
	insert(oldID, "30 days")
	count := func(id string) (n int64) {
		require.NoError(t, db.Raw("SELECT count(*) FROM outbox_events WHERE id = ?", id).Scan(&n).Error)
		return n
	}

	require.Eventually(t, func() bool { return count(oldID) == 0 }, 30*time.Second, 100*time.Millisecond, "the old published row was not pruned")
	assert.EqualValues(t, 1, count(freshID))
	cancel()
	require.NoError(t, <-done)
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
			name:    "health port is zero",
			setup:   func(t *testing.T) { t.Setenv("HTTP_PORT", "0") },
			wantErr: `invalid HTTP_PORT "0"`,
		},
		{
			name:    "health port is not a number",
			setup:   func(t *testing.T) { t.Setenv("HTTP_PORT", "http") },
			wantErr: `invalid HTTP_PORT "http"`,
		},
		{
			name:    "outbox retention is not a duration",
			setup:   func(t *testing.T) { t.Setenv("PRODUCT_CATALOG_MANAGEMENT_OUTBOX_RETENTION", "soon") },
			wantErr: "PRODUCT_CATALOG_MANAGEMENT_OUTBOX_RETENTION",
		},
		{
			name:    "outbox retention is not positive",
			setup:   func(t *testing.T) { t.Setenv("PRODUCT_CATALOG_MANAGEMENT_OUTBOX_RETENTION", "0s") },
			wantErr: "PRODUCT_CATALOG_MANAGEMENT_OUTBOX_RETENTION",
		},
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
			name: "health port taken",
			setup: func(t *testing.T) {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				require.NoError(t, err)
				t.Cleanup(func() { _ = ln.Close() })
				_, port, err := net.SplitHostPort(ln.Addr().String())
				require.NoError(t, err)
				t.Setenv("HTTP_PORT", port)
			},
			wantErr: "failed to start health server",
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
				newSharedPublisher = func(string) (rabbitmq.Publisher, error) {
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

// brokerConnectionNames lists the connection_name of every connection on the broker.
func brokerConnectionNames(t *testing.T, rmq *tcrabbitmq.RabbitMQContainer) []string {
	t.Helper()
	base, err := rmq.PortEndpoint(context.Background(), "15672/tcp", "http")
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

// The production failure: the broker drops the service's connections while it runs. The
// service must keep working afterwards: the three consumers are rebuilt on the reconnected
// connection (commands and queries are answered again) and the publisher redials (the replies
// go through it). Runs against a broker this test owns: close_all_connections drops every
// client connection on it.
func TestRun_ResumesConsumingAndPublishingAfterBrokerConnectionLoss(t *testing.T) {
	useInfra(t)
	ctx := context.Background()
	rmq, err := tcrabbitmq.Run(ctx, "rabbitmq:3.12-management",
		tcrabbitmq.WithAdminPassword("guest"), tcrabbitmq.WithAdminUsername("guest"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = rmq.Terminate(ctx) })
	url, err := rmq.AmqpURL(ctx)
	require.NoError(t, err)
	require.NoError(t, awaitBroker(url, brokerReadyTimeout), "rabbitmq container started but the broker is not ready")
	t.Setenv("RABBITMQ_URL", url)
	// Long enough that the readiness check can observe the reconnect window.
	rabbitRetryDelay = 750 * time.Millisecond
	probePort := boundProbePort(t)

	logger, logs := newLogger()
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(runCtx, logger) }()
	port := probePort()
	require.Eventually(t, func() bool {
		return strings.Contains(logs.String(), "Product Catalog Management Service Started")
	}, 60*time.Second, 100*time.Millisecond, "service did not start; logs:\n%s", logs.String())

	// roundTrip creates a catalog through the command queue and lists catalogs through the query
	// queue; each is answered through the service's publisher, so a reply proves consume and
	// publish. The bindings are made by the consumers when they start, and a request published
	// before that is unroutable, so the requests are repeated until both are answered.
	roundTrip := func(name string) {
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
		q, err := ch.QueueDeclare("", false, true, true, false, nil)
		require.NoError(t, err)
		replies, err := ch.Consume(q.Name, "", true, true, false, false, nil)
		require.NoError(t, err)

		send := func() {
			for corr, req := range map[string]struct{ key, body string }{
				"create": {"cmd.catalog.catalog.create", `{"name":"` + name + `"}`},
				"list":   {"query.catalog.catalog.list", `{}`},
			} {
				require.NoError(t, ch.PublishWithContext(ctx, "catalog_events", req.key, false, false, amqp.Publishing{
					ContentType: "application/json", ReplyTo: q.Name, CorrelationId: corr, Body: []byte(req.body),
				}))
			}
		}
		got := map[string]bool{}
		deadline := time.After(60 * time.Second)
		retry := time.NewTicker(2 * time.Second)
		defer retry.Stop()
		send()
		for len(got) < 2 {
			select {
			case r := <-replies:
				got[r.CorrelationId] = true
			case <-retry.C:
				send()
			case <-deadline:
				t.Fatalf("missing replies (got %v): the service did not consume or publish", got)
			}
		}
	}

	roundTrip("before-loss")
	waitProbe(t, port, "/readyz", http.StatusOK)
	require.Eventually(t, func() bool {
		names := brokerConnectionNames(t, rmq)
		return slices.Contains(names, connectionName) && slices.Contains(names, publisherConnectionName)
	}, 20*time.Second, 200*time.Millisecond, "connection names in the broker UI")

	code, _, err := rmq.Exec(ctx, []string{"rabbitmqctl", "close_all_connections", "test"})
	require.NoError(t, err)
	require.Equal(t, 0, code)

	// While the supervisor rebuilds the connection the service is not ready (readiness, /health
	// alike) but stays alive: a broker outage must not make the orchestrator kill the pod.
	waitProbe(t, port, "/readyz", http.StatusServiceUnavailable)
	assert.Equal(t, http.StatusServiceUnavailable, probeStatus(port, "/health"))
	assert.Equal(t, http.StatusOK, probeStatus(port, "/healthz"))

	roundTrip("after-loss")
	waitProbe(t, port, "/readyz", http.StatusOK)
	// The RPC consumer is rebuilt as well: its queue has a consumer again.
	probe, err := amqp.Dial(url)
	require.NoError(t, err)
	defer func() { _ = probe.Close() }()
	pch, err := probe.Channel()
	require.NoError(t, err)
	for _, queue := range []string{"catalog_commands", "catalog_queries", "catalog_rpc_queue"} {
		require.Eventually(t, func() bool {
			info, err := pch.QueueDeclarePassive(queue, true, false, false, false, nil)
			if err != nil { // a failed passive declare closes the channel
				pch, _ = probe.Channel()
				return false
			}
			return info.Consumers == 1
		}, 30*time.Second, 200*time.Millisecond, "%s has a consumer again", queue)
	}

	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("run did not stop after the context was cancelled")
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
