package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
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
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	rabbitContainer "github.com/testcontainers/testcontainers-go/modules/rabbitmq"
	"github.com/testcontainers/testcontainers-go/wait"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormLogger "gorm.io/gorm/logger"

	"tmf/pkg/outbox"
	"tmf/pkg/porttest"
	"tmf/pkg/rabbitmq"
	"tmf/pkg/rabbitmq/rabbittest"
	transportRabbit "tmf/services/customer-management/internal/transport/rabbitmq"
)

var (
	pgURL     string // admin connection string of the shared Postgres container
	rabbitURL string
)

func TestMain(m *testing.M) {
	ctx := context.Background()
	listenHTTP = kernelAssignedPort(listenHTTP)
	shutdownSettle = 10 * time.Millisecond // production pauses 1s on exit; tests need not

	pg, err := postgres.Run(ctx, "postgres:15",
		postgres.WithDatabase("testdb"), postgres.WithUsername("postgres"), postgres.WithPassword("password"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).WithStartupTimeout(60*time.Second)))
	if err != nil {
		log.Fatalf("failed to start postgres: %v", err)
	}
	rabbit, err := rabbitContainer.Run(ctx, "rabbitmq:3-management",
		testcontainers.WithWaitStrategy(wait.ForAll(
			wait.ForLog("Server startup complete"),
			wait.ForListeningPort("5672/tcp"),
		).WithDeadline(60*time.Second)))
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
		if err = awaitBroker(rabbitURL, brokerReadyTimeout); err != nil {
			log.Printf("rabbitmq container started but the broker is not ready: %v", err)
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

// dialWithRetry retries the first connection: the published port can refuse or reset
// connections briefly after the container reports ready, especially under parallel load.
func dialWithRetry(url string) (*amqp.Connection, error) {
	deadline := time.Now().Add(30 * time.Second)
	for {
		conn, err := amqp.Dial(url)
		if err == nil || time.Now().After(deadline) {
			return conn, err
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// declareListenerTopology creates what production provisions externally (the listener only
// passively declares its queues).
func declareListenerTopology(url string) error {
	conn, err := dialWithRetry(url)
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
	httpPort := boundHTTPPort(t)
	t.Setenv("POSTGRES_URL", newDatabase(t))
	t.Setenv("RABBITMQ_URL", rabbitURL)
	t.Setenv("HTTP_PORT", testHTTPPort)
	for k, v := range erasureEnvDefaults {
		t.Setenv(k, v)
	}

	oldExit := osExit
	t.Cleanup(func() { osExit = oldExit })
	exitCode := -1
	osExit = func(code int) { exitCode = code }

	done := make(chan struct{})
	go func() {
		main()
		close(done)
	}()

	port := httpPort()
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
	boundPort func() string // the port the HTTP server bound; valid once run has started
	dbDial    func(string) (*gorm.DB, error)
	rabbit    func(string) (*amqp.Connection, error)
	publisher func(string) (rabbitmq.Publisher, error)
	listener  func(*amqp.Connection) (commandListener, error)
	consumer  func(*amqp.Connection) (rabbitmq.Consumer, error)
}

func newDeps(t *testing.T) *deps {
	d := &deps{
		boundPort: boundHTTPPort(t),
		env:       map[string]string{"POSTGRES_URL": newDatabase(t), "RABBITMQ_URL": rabbitURL, "HTTP_PORT": testHTTPPort},
		dbDial: func(dsn string) (*gorm.DB, error) {
			return gorm.Open(gormPostgres.Open(dsn), &gorm.Config{})
		},
		rabbit:    amqp.Dial,
		publisher: func(string) (rabbitmq.Publisher, error) { return &mockPublisher{}, nil },
		listener:  func(c *amqp.Connection) (commandListener, error) { return transportRabbit.NewListener(c) },
		consumer:  func(*amqp.Connection) (rabbitmq.Consumer, error) { return &mockConsumer{}, nil },
	}
	return d
}

// port waits for the HTTP server of a run started in the background and returns its port.
func (d *deps) port() string {
	p := d.boundPort()
	d.boundPort = func() string { return p }
	return p
}

func (d *deps) run(ctx context.Context) error {
	return run(ctx,
		erasureTestEnv(func(k, f string) string {
			if v, ok := d.env[k]; ok {
				return v
			}
			return f
		}),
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

func TestRun_PublisherCloseFailureIsLoggedNotReturned(t *testing.T) {
	logs := captureDefaultLogs(t)
	d := newDeps(t)
	d.publisher = func(string) (rabbitmq.Publisher, error) {
		return &mockPublisher{closeErr: fmt.Errorf("publisher close failed")}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	require.NoError(t, d.run(ctx))
	assert.Contains(t, logs.String(), "Failed to close publisher")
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

// lockedBuffer is a log sink safe for slog handlers writing from several goroutines.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureDefaultLogs routes the default slog logger (used by run and the outbox worker) to a buffer.
func captureDefaultLogs(t *testing.T) *lockedBuffer {
	t.Helper()
	buf := &lockedBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return buf
}

// A listener that cannot start (its connection is gone) must take the process down: run
// returns the error (main exits non-zero) after logging that the listener stopped, and the
// outbox worker's stop is logged before run returns so main's exit cannot cut it off.
func TestRun_ListenerStartFailureIsReturnedAndLogged(t *testing.T) {
	logs := captureDefaultLogs(t)
	d := newDeps(t)
	// The supervised connection is healthy; the listener was built on a closed one, so its
	// Start fails with the connection up: a real failure, not a connection loss.
	d.listener = func(*amqp.Connection) (commandListener, error) {
		return transportRabbit.NewListener(closedConn(t))
	}

	err := d.run(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "listener stopped")
	assert.Contains(t, logs.String(), `"msg":"listener stopped"`)
	assert.Contains(t, logs.String(), "Stopping Outbox Worker")
}

// stubListener is a commandListener whose Start returns what the test wants.
type stubListener struct{ err error }

func (s stubListener) Start(context.Context, *transportRabbit.Handlers) error { return s.err }

// Start returning nil while the context is live would leave the service running with no
// command consumer: it takes the process down like any other listener failure.
func TestRun_ListenerReturningNilWhileRunningIsAnError(t *testing.T) {
	d := newDeps(t)
	d.listener = func(*amqp.Connection) (commandListener, error) { return stubListener{}, nil }

	err := d.run(context.Background())
	require.ErrorIs(t, err, errListenerStopped)
	assert.Contains(t, err.Error(), "listener stopped")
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
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- d.run(ctx) }()
	port := d.port()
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

// stalledPublisher blocks in Publish like a publish stuck in a TCP write: it ignores its
// context until release is closed.
type stalledPublisher struct {
	mockPublisher
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (p *stalledPublisher) Publish(ctx context.Context, exchange, routingKey string, body any) error {
	p.once.Do(func() { close(p.started) })
	<-p.release
	return nil
}

// A publish stalled in a write must not hang shutdown: run gives up waiting for the outbox
// worker after outboxStopTimeout, logs it and returns.
func TestRun_StalledOutboxPublishDoesNotHangShutdown(t *testing.T) {
	logs := captureDefaultLogs(t)
	oldTimeout := outboxStopTimeout
	outboxStopTimeout = 300 * time.Millisecond
	t.Cleanup(func() { outboxStopTimeout = oldTimeout })

	pub := &stalledPublisher{started: make(chan struct{}), release: make(chan struct{})}
	// Cleanups run last-in-first-out: release the stalled publish, then wait for the
	// abandoned outbox worker to log its stop, so a worker that never exits is caught.
	t.Cleanup(func() {
		assert.Eventually(t, func() bool { return strings.Contains(logs.String(), "Stopping Outbox Worker") },
			10*time.Second, 20*time.Millisecond, "the abandoned outbox worker did not exit after the publish was released")
	})
	t.Cleanup(func() { close(pub.release) })

	d := newDeps(t)
	d.publisher = func(string) (rabbitmq.Publisher, error) { return pub, nil }
	d.dbDial = func(dsn string) (*gorm.DB, error) {
		db, err := gorm.Open(gormPostgres.Open(dsn), &gorm.Config{})
		if err != nil {
			return nil, err
		}
		err = db.Exec(`INSERT INTO outbox_events (id, routing_key, payload) VALUES (gen_random_uuid(), 'customer.test', '{}')`).Error
		return db, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- d.run(ctx) }()
	select {
	case <-pub.started:
	case <-time.After(30 * time.Second):
		t.Fatal("the outbox worker never published")
	}
	cancel()

	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("run hung on the stalled outbox publish")
	}
	assert.Contains(t, logs.String(), "Timed out waiting for outbox worker to stop")
}

// A clean stop closes the supervised connection and the publisher's own one without logging
// an ERROR for either.
func TestRun_CleanShutdownLogsNoCloseError(t *testing.T) {
	logs := captureDefaultLogs(t)
	d := newDeps(t)
	d.publisher = rabbitmq.NewPublisher
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- d.run(ctx) }()
	waitHealthy(t, d.port())
	// /health answers before the listener is consuming; stopping then would make the listener
	// log an ERROR for the connection closing under its setup, which is not a close error.
	require.Eventually(t, func() bool { return strings.Contains(logs.String(), "listener started") },
		30*time.Second, 20*time.Millisecond)
	cancel()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("run did not return")
	}
	assert.NotContains(t, logs.String(), `"level":"ERROR"`)
}

// brokerConnectionNames lists the connection_name of every connection on the broker.
func brokerConnectionNames(t *testing.T, rmq *rabbitContainer.RabbitMQContainer) []string {
	t.Helper()
	base, err := rmq.PortEndpoint(context.Background(), "15672/tcp", "http")
	require.NoError(t, err)
	names, err := rabbittest.ConnectionNames(base)
	require.NoError(t, err)
	return names
}

// The production failure: the broker drops the service's connections while it runs. The service
// must keep working afterwards, not just stay up: the command listener and the RPC consumer are
// rebuilt on the reconnected connection (they consume again) and the publisher redials (the
// replies, which go through it, are published again). Runs against a broker this test owns:
// close_all_connections drops every client connection on it.
func TestRun_ResumesPublishingAndConsumingAfterBrokerConnectionLoss(t *testing.T) {
	ctx := context.Background()
	rmq, err := rabbitContainer.Run(ctx, "rabbitmq:3-management",
		testcontainers.WithWaitStrategy(wait.ForAll(
			wait.ForLog("Server startup complete"),
			wait.ForListeningPort("5672/tcp"),
		).WithDeadline(60*time.Second)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = rmq.Terminate(ctx) })
	url, err := rmq.AmqpURL(ctx)
	require.NoError(t, err)
	require.NoError(t, awaitBroker(url, brokerReadyTimeout), "rabbitmq container started but the broker is not ready")
	require.NoError(t, declareListenerTopology(url))

	oldDelay := rabbitRetryDelay
	rabbitRetryDelay = 100 * time.Millisecond
	t.Cleanup(func() { rabbitRetryDelay = oldDelay })

	d := newDeps(t)
	d.env["RABBITMQ_URL"] = url
	d.rabbit = func(u string) (*amqp.Connection, error) { return rabbitmq.DialNamed(u, connectionName) }
	d.publisher = func(u string) (rabbitmq.Publisher, error) {
		return rabbitmq.NewNamedPublisher(u, publisherConnectionName)
	}
	d.consumer = func(conn *amqp.Connection) (rabbitmq.Consumer, error) {
		return rabbitmq.NewConsumerWithConnection(conn, "customer.events", "customer_rpc_queue")
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- d.run(runCtx) }()
	waitHealthy(t, d.port())

	// roundTrip sends one command to the listener and one RPC query to the RPC consumer; each
	// is answered through the service's publisher, so a reply proves both consume and publish.
	roundTrip := func() {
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

		// The listener binds its queue when it starts, and a command published before that (or
		// while it is being rebuilt) is unroutable, so the requests are repeated until both
		// are answered.
		send := func() {
			require.NoError(t, ch.PublishWithContext(ctx, transportRabbit.CommandExchange, "query.customer.search", false, false,
				amqp.Publishing{
					ContentType: "application/json", ReplyTo: q.Name, CorrelationId: "search",
					Headers: amqp.Table{"Authorization": "Bearer test-token", "user": "tester"},
					Body:    []byte(`{}`),
				}))
			require.NoError(t, ch.PublishWithContext(ctx, "customer.events", "query.customer.get", false, false,
				amqp.Publishing{
					ContentType: "application/json", ReplyTo: q.Name, CorrelationId: "rpc",
					Body: []byte(`{"customerId":"does-not-exist"}`),
				}))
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

	roundTrip()
	require.Eventually(t, func() bool {
		names := brokerConnectionNames(t, rmq)
		return slices.Contains(names, connectionName) && slices.Contains(names, publisherConnectionName) &&
			slices.Contains(names, partyRPCConnectionName)
	}, 20*time.Second, 200*time.Millisecond, "connection names in the broker UI")

	code, _, err := rmq.Exec(ctx, []string{"rabbitmqctl", "close_all_connections", "test"})
	require.NoError(t, err)
	require.Equal(t, 0, code)

	roundTrip()
	waitHealthy(t, d.port()) // /health follows the replacement connection

	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("run did not stop after the context was cancelled")
	}
}

// stallProxy forwards TCP between a client and the broker until freeze is called, after which
// it stops reading from the client so the client's writes fill the socket buffers and block
// like a publish stuck in a TCP write.
type stallProxy struct {
	ln     net.Listener
	target string
	frozen chan struct{}
	once   sync.Once
	mu     sync.Mutex
	conns  []net.Conn
}

func newStallProxy(t *testing.T, target string) *stallProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p := &stallProxy{ln: ln, target: target, frozen: make(chan struct{})}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			// A tiny receive buffer keeps the proxy's own buffering small, so a modest payload is
			// enough to stall the publisher's write.
			if tc, ok := c.(*net.TCPConn); ok {
				_ = tc.SetReadBuffer(4096)
			}
			up, err := net.Dial("tcp", target)
			if err != nil {
				_ = c.Close()
				continue
			}
			p.mu.Lock()
			p.conns = append(p.conns, c, up)
			p.mu.Unlock()
			go func() { _, _ = io.Copy(c, up) }()
			go func() {
				buf := make([]byte, 4096)
				for {
					select {
					case <-p.frozen:
						return
					default:
					}
					_ = c.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
					n, err := c.Read(buf)
					if n > 0 {
						if _, werr := up.Write(buf[:n]); werr != nil {
							return
						}
					}
					if err != nil {
						var ne net.Error
						if errors.As(err, &ne) && ne.Timeout() {
							continue
						}
						return
					}
				}
			}()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, c := range p.conns {
			_ = c.Close()
		}
	})
	return p
}

func (p *stallProxy) freeze() { p.once.Do(func() { close(p.frozen) }) }

// freezingPublisher is the real publisher; its first Publish freezes the proxy so the write
// stalls while holding the publisher's mutex.
type freezingPublisher struct {
	rabbitmq.Publisher
	proxy   *stallProxy
	started chan struct{}
}

func (p *freezingPublisher) Publish(ctx context.Context, exchange, routingKey string, body any) error {
	p.proxy.freeze()
	close(p.started)
	return p.Publisher.Publish(ctx, exchange, routingKey, body)
}

// The real publisher's Close must not deadlock behind a Publish that is stalled in a TCP
// write while holding the publisher mutex: run still returns (the close fails on the socket
// deadline and is logged).
func TestRun_RealPublisherCloseDoesNotHangWhileStalledPublishHoldsMutex(t *testing.T) {
	logs := captureDefaultLogs(t)
	// The outbox worker is stuck in the stalled write, so run's wait for it only ends at this
	// timeout (the close that unsticks it runs afterwards); shorten it from the 5s default.
	oldTimeout := outboxStopTimeout
	outboxStopTimeout = 300 * time.Millisecond
	t.Cleanup(func() { outboxStopTimeout = oldTimeout })

	u, err := url.Parse(rabbitURL)
	require.NoError(t, err)
	proxy := newStallProxy(t, u.Host)
	proxyURL := *u
	proxyURL.Host = proxy.ln.Addr().String()

	pub := &freezingPublisher{proxy: proxy, started: make(chan struct{})}

	d := newDeps(t)
	// Only the publisher goes through the proxy: freezing it must not stall the service's other
	// connections.
	d.publisher = func(string) (rabbitmq.Publisher, error) {
		real, err := rabbitmq.NewPublisher(proxyURL.String())
		pub.Publisher = real
		return pub, err
	}
	// A payload larger than the (tiny, see newStallProxy) receive window plus the client's send
	// buffer, so the write blocks once the proxy stops reading.
	big := strings.Repeat("x", 1<<20)
	d.dbDial = func(dsn string) (*gorm.DB, error) {
		// Silent: the default logger would print the whole payload.
		db, err := gorm.Open(gormPostgres.Open(dsn), &gorm.Config{Logger: gormLogger.Discard})
		if err != nil {
			return nil, err
		}
		err = db.Exec(`INSERT INTO outbox_events (id, routing_key, payload) VALUES (gen_random_uuid(), 'customer.test', ?::jsonb)`,
			`{"d":"`+big+`"}`).Error
		return db, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- d.run(ctx) }()
	select {
	case <-pub.started:
	case <-time.After(30 * time.Second):
		t.Fatal("the outbox worker never published")
	}
	time.Sleep(200 * time.Millisecond) // let the write fill the buffers and block (if it has not, run's close succeeds and the final assertion fails)
	cancel()

	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("run hung closing the real publisher behind a stalled publish")
	}
	// The close gave up on the stalled write (socket deadline) instead of waiting for it.
	assert.Contains(t, logs.String(), "Failed to close publisher")
}

// An unusable retention stops the start before anything is dialled, naming the variable.
func TestRun_RejectsInvalidOutboxRetention(t *testing.T) {
	for _, bad := range []string{"soon", "0s", "-1h"} {
		d := newDeps(t)
		d.env["CUSTOMER_MANAGEMENT_OUTBOX_RETENTION"] = bad
		dialed := false
		d.rabbit = func(string) (*amqp.Connection, error) { dialed = true; return nil, errors.New("dialled") }

		err := d.run(context.Background())

		require.Error(t, err, bad)
		assert.Contains(t, err.Error(), "CUSTOMER_MANAGEMENT_OUTBOX_RETENTION")
		assert.False(t, dialed, bad)
	}
}

// run starts the pruner of published outbox rows once the service is up and waits for it to stop
// before returning.
func TestRun_StartsAndStopsTheOutboxPruner(t *testing.T) {
	started, stopped := make(chan struct{}), make(chan struct{})
	oldRun, oldInterval := runOutboxPruner, outboxPruneInterval
	runOutboxPruner = func(ctx context.Context, _ *outbox.Pruner) {
		close(started)
		<-ctx.Done()
		close(stopped)
	}
	t.Cleanup(func() { runOutboxPruner, outboxPruneInterval = oldRun, oldInterval })
	d := newDeps(t)
	d.env["CUSTOMER_MANAGEMENT_OUTBOX_RETENTION"] = "1h"
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.run(ctx) }()

	select {
	case <-started:
	case <-time.After(30 * time.Second):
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
