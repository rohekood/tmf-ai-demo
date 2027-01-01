package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tmf/pkg/apiauth/apiauthtest"
	"tmf/pkg/health"
	"tmf/pkg/outbox"
	"tmf/pkg/porttest"
	prabbit "tmf/pkg/rabbitmq"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/modules/rabbitmq"
	"github.com/testcontainers/testcontainers-go/wait"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

var (
	testDBURL     string
	testRabbitURL string
	// testIssuer is the token issuer the service under test trusts, started by runTests.
	testIssuer *apiauthtest.Issuer
)

// token mints a token of the test issuer.
func token(sub string, scopes ...string) string {
	return testIssuer.Token(apiauthtest.Claims{Sub: sub, Scopes: scopes})
}

// operatorToken holds every scope the API checks: the token the helpers send.
func operatorToken() string {
	return token("test-operator", "troubleticket:read:any", "troubleticket:create:any", "troubleticket:update:any")
}

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

// runTests starts the containers and runs the tests. The containers are terminated by defers,
// so one that already started is cleaned up even when the other fails to start.
func runTests(m *testing.M) int {
	ctx := context.Background()

	pgContainer, err := postgres.Run(ctx,
		"postgres:15",
		postgres.WithDatabase("assurance_db"),
		postgres.WithUsername("testuser"),
		postgres.WithPassword("testpass"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).WithStartupTimeout(30*time.Second)),
	)
	// Terminate even when Run returns an error: it may still hand back the started container.
	defer func() {
		if pgContainer != nil {
			_ = pgContainer.Terminate(ctx)
		}
	}()
	if err != nil {
		log.Printf("Failed to start postgres container: %v", err)
	} else if connStr, connErr := pgContainer.ConnectionString(ctx, "sslmode=disable"); connErr != nil {
		log.Printf("Failed to get postgres connection string: %v", connErr)
	} else {
		testDBURL = connStr
	}

	rmqContainer, err := rabbitmq.Run(ctx,
		"rabbitmq:3.12-management-alpine",
		testcontainers.WithEnv(map[string]string{
			"RABBITMQ_DEFAULT_USER": "admin",
			"RABBITMQ_DEFAULT_PASS": "admin",
		}),
	)
	defer func() {
		if rmqContainer != nil {
			_ = rmqContainer.Terminate(ctx)
		}
	}()
	if err != nil {
		log.Printf("Failed to start rabbitmq container: %v", err)
	} else if amqpURL, urlErr := rmqContainer.AmqpURL(ctx); urlErr != nil {
		log.Printf("Failed to get rabbitmq AMQP URL: %v", urlErr)
	} else {
		testRabbitURL = strings.Replace(amqpURL, "guest:guest", "admin:admin", 1)
	}
	if testDBURL == "" || testRabbitURL == "" {
		log.Print("Failed to initialize testcontainers: DB or RabbitMQ URL is empty")
		return 1
	}

	var stopIssuer func()
	testIssuer, stopIssuer = apiauthtest.Start()
	defer stopIssuer()

	defaultPort = testProbePort
	listen = kernelAssignedPort(listen)
	return m.Run()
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
	old := listen
	listen = func(addr string, h http.Handler) (*health.Server, error) {
		srv, err := old(addr, h)
		if err == nil {
			bound.Record(srv.Addr())
		}
		return srv, err
	}
	t.Cleanup(func() { listen = old })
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

func testEnv(k string) string {
	switch k {
	case "DB_URL":
		return testDBURL
	case "RABBITMQ_URL":
		return testRabbitURL
	case "AUTH_ISSUER_URL":
		return testIssuer.URL
	case "AUTH_AUDIENCE":
		return apiauthtest.Audience
	case serviceAlertQueueEnv:
		// On for the suite (the broker of the tests provisions the queue); the off state sets "".
		return serviceAlertQueue
	}
	return ""
}

func envWith(overrides map[string]string) func(string) string {
	return func(k string) string {
		if v, ok := overrides[k]; ok {
			return v
		}
		return testEnv(k)
	}
}

func TestRun_RequiredAndInvalidConfiguration(t *testing.T) {
	err := run(context.Background(), func(string) string { return "" })
	assert.EqualError(t, err, "DB_URL environment variable is required")

	err = run(context.Background(), func(k string) string {
		if k == "DB_URL" {
			return "postgres://unreachable.invalid/db"
		}
		return ""
	})
	assert.EqualError(t, err, "RABBITMQ_URL environment variable is required")

	err = run(context.Background(), envWith(map[string]string{"HTTP_PORT": "0"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid HTTP_PORT")
}

func TestRun_BadDatabaseURL(t *testing.T) {
	err := run(context.Background(), envWith(map[string]string{"DB_URL": "postgres://u:p@localhost:5432/d?sslmode=bogus&connect_timeout=1"}))
	require.Error(t, err)
}

func TestRun_FailsWhenTheDatabaseIsUnreachable(t *testing.T) {
	origMigrate := migrate
	defer func() { migrate = origMigrate }()
	migrate = func(string) error { return errors.New("migration refused") }

	err := run(context.Background(), testEnv)

	assert.EqualError(t, err, "migration refused")
}

func TestRun_RabbitDialFails(t *testing.T) {
	orig := dialRabbit
	dialRabbit = func(string) (*amqp.Connection, error) { return nil, errors.New("broker down") }
	defer func() { dialRabbit = orig }()

	err := run(context.Background(), envWith(map[string]string{"DB_URL": newDatabase(t, "assurance_dial")}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to RabbitMQ")
}

func TestRun_FailsWhenTheHTTPPortIsTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)

	err = run(context.Background(), envWith(map[string]string{"HTTP_PORT": port, "DB_URL": newDatabase(t, "assurance_port")}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to start http server")
}

var dbCounter atomic.Int64

// newDatabase creates an empty, uniquely named database on the test Postgres and returns its URL;
// it is dropped on cleanup.
func newDatabase(t *testing.T, prefix string) string {
	t.Helper()
	name := fmt.Sprintf("%s_%d_%d", prefix, dbCounter.Add(1), time.Now().UnixNano())
	admin, err := gorm.Open(gormPostgres.Open(testDBURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := admin.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
	t.Cleanup(func() { _ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)").Error })
	return strings.Replace(testDBURL, "/assurance_db?", "/"+name+"?", 1)
}

func TestRun_ServesProbesAndShutsDown(t *testing.T) {
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"HTTP_PORT": testProbePort, "DB_URL": newDatabase(t, "assurance_probe")}))
	}()
	port := probePort()

	waitProbe(t, port, "/healthz", http.StatusOK)
	waitProbe(t, port, "/readyz", http.StatusOK)
	cancel()
	require.NoError(t, <-done)
}

func TestRun_ServesThePendingOrderGaugesWithoutAToken(t *testing.T) {
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"HTTP_PORT": testProbePort, "DB_URL": newDatabase(t, "assurance_metrics")}))
	}()
	port := probePort()
	waitProbe(t, port, "/readyz", http.StatusOK)

	resp, err := http.Get("http://127.0.0.1:" + port + "/metrics")
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode, "open like the probes: a scraper has no operator token")
	assert.Contains(t, string(body), "assurance_order_sla_pending 0\n")
	assert.Contains(t, string(body), "assurance_order_sla_pending_oldest_age_seconds 0\n")
	assert.Equal(t, http.StatusUnauthorized, probeStatus(port, "/tmf-api/troubleTicket/v4/troubleTicket"), "the API still needs a token")
	cancel()
	require.NoError(t, <-done)
}

func TestMain_RunsUntilSignalled(t *testing.T) {
	t.Setenv("DB_URL", newDatabase(t, "assurance_main"))
	t.Setenv("RABBITMQ_URL", testRabbitURL)
	t.Setenv("AUTH_ISSUER_URL", testIssuer.URL)
	t.Setenv("AUTH_AUDIENCE", apiauthtest.Audience)
	t.Setenv("HTTP_PORT", testProbePort)
	go func() {
		time.Sleep(1500 * time.Millisecond)
		if p, err := os.FindProcess(os.Getpid()); err == nil {
			_ = p.Signal(os.Interrupt)
		}
	}()

	main()
}

func TestMain_FatalErrorExitsWithOne(t *testing.T) {
	t.Setenv("DB_URL", "")
	code := -1
	orig := exit
	exit = func(c int) { code = c }
	defer func() { exit = orig }()

	main()

	assert.Equal(t, 1, code, "main must exit non-zero when run fails")
}

// TestRun_EndToEnd drives the real wiring through the broker: the decomposition's create command
// stores an acknowledged service order and announces it, a duplicate command changes and announces
// nothing, REST moves the order through the state machine (every change is one event on
// ex.domain.service, a repeated or forbidden move is none), and a command that can never be
func TestRun_ResumesConsumingAfterBrokerConnectionLoss(t *testing.T) {
	ctx := context.Background()
	rmq, err := rabbitmq.Run(ctx, "rabbitmq:3.12-management-alpine")
	require.NoError(t, err)
	t.Cleanup(func() { _ = rmq.Terminate(ctx) })
	url, err := rmq.AmqpURL(ctx)
	require.NoError(t, err)

	oldDelay := rabbitRetryDelay
	rabbitRetryDelay = 750 * time.Millisecond
	t.Cleanup(func() { rabbitRetryDelay = oldDelay })
	probePort := boundProbePort(t)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(runCtx, envWith(map[string]string{
			"DB_URL": newDatabase(t, "assurance_loss"), "RABBITMQ_URL": url, "HTTP_PORT": testProbePort,
		}))
	}()
	port := probePort()

	consumers := func() int {
		conn, err := amqp.Dial(url)
		if err != nil {
			return -1
		}
		defer func() { _ = conn.Close() }()
		ch, err := conn.Channel()
		if err != nil {
			return -1
		}
		total := 0
		for _, name := range []string{serviceQueue, serviceAlertQueue, orderQueue, orderSLAQueue} {
			q, err := ch.QueueDeclarePassive(name, true, false, false, false, nil)
			if err != nil {
				return -1
			}
			total += q.Consumers
		}
		_ = ch.Close()
		return total
	}
	waitConsumers := func() {
		t.Helper()
		require.Eventually(t, func() bool { return consumers() == 4 }, 60*time.Second, 200*time.Millisecond,
			"every queue must have a consumer")
	}

	waitConsumers()
	waitProbe(t, port, "/readyz", http.StatusOK)

	code, _, err := rmq.Exec(ctx, []string{"rabbitmqctl", "close_all_connections", "test"})
	require.NoError(t, err)
	require.Equal(t, 0, code)

	waitProbe(t, port, "/readyz", http.StatusServiceUnavailable)
	assert.Equal(t, http.StatusOK, probeStatus(port, "/healthz"), "a broker outage must not make the orchestrator kill the pod")
	waitConsumers()
	waitProbe(t, port, "/readyz", http.StatusOK)

	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("run did not stop after the context was cancelled")
	}
}

func purgeSharedQueues(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		conn, err := amqp.Dial(testRabbitURL)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for _, name := range []string{serviceQueue, serviceAlertQueue, orderQueue, orderSLAQueue, orderSLAQueue + ".dlq"} {
			ch, err := conn.Channel()
			if err != nil {
				return
			}
			if _, err := ch.QueuePurge(name, false); err != nil {
				_ = ch.Close()
				continue
			}
			_ = ch.Close()
		}
	})
}

// publishRouted publishes the body once it is routed to a queue. The service declares and binds its
// queue after it starts, so a mandatory publish that comes back unroutable is retried on a fresh
// channel; once it is accepted it is never sent again.
func publishRouted(t *testing.T, conn *amqp.Connection, exchange, key string, body []byte) {
	t.Helper()
	require.Eventually(t, func() bool {
		ch, err := conn.Channel()
		if err != nil {
			return false
		}
		defer func() { _ = ch.Close() }()
		if err := ch.Confirm(false); err != nil {
			return false
		}
		returns := ch.NotifyReturn(make(chan amqp.Return, 1))
		confirms := ch.NotifyPublish(make(chan amqp.Confirmation, 1))
		if err := ch.PublishWithContext(context.Background(), exchange, key, true, false,
			amqp.Publishing{ContentType: "application/json", Body: body}); err != nil {
			return false
		}
		select {
		case c := <-confirms:
			// A returned message is delivered before its ack.
			select {
			case <-returns:
				return false
			default:
				return c.Ack
			}
		case <-time.After(5 * time.Second):
			return false
		}
	}, 30*time.Second, 100*time.Millisecond, "the command was never routed to a queue")
}

// TestRun_FailsAnOrderWhoseResourceOrderIsNeverAnswered runs the monitor for real: with nobody
// answering (no queue takes the resource command), the order fails after the configured limit with
// a reason and its release is queued.
func TestRun_PublisherFails(t *testing.T) {
	orig := newPublisher
	newPublisher = func(string) (prabbit.Publisher, error) { return nil, errors.New("broker refused") }
	defer func() { newPublisher = orig }()

	err := run(context.Background(), envWith(map[string]string{"DB_URL": newDatabase(t, "assurance_publisher")}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create publisher: broker refused")
}

func TestRun_StartsTheOutboxPruner(t *testing.T) {
	ran := make(chan struct{}, 1)
	orig, origInterval := runOutboxPruner, outboxPruneInterval
	runOutboxPruner = func(ctx context.Context, _ *outbox.Pruner) { ran <- struct{}{}; <-ctx.Done() }
	defer func() { runOutboxPruner, outboxPruneInterval = orig, origInterval }()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "assurance_pruner"), "HTTP_PORT": testProbePort}))
	}()

	select {
	case <-ran:
	case <-time.After(60 * time.Second):
		t.Fatal("the pruner did not start")
	}
	cancel()
	require.NoError(t, <-done)
}

// TestRun_ResourceAllocationEndToEnd drives the fulfilment step through the broker, with the test
// playing Resource Allocation: a decomposed order with two GPON access services becomes inProgress
// and sends one cmd.resource.order.create per service on ex.domain.resource (mandatory, so it waits
// in the outbox until a queue is bound), the answers evt.resource.order.completed|failed drive the
// state, a failure gives the other service's resources back with cmd.resource.order.cancel, and a

func TestRun_InvalidOutboxRetention(t *testing.T) {
	err := run(context.Background(), envWith(map[string]string{"ASSURANCE_OUTBOX_RETENTION": "soon"}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "ASSURANCE_OUTBOX_RETENTION")
}

// stubConsumer fails Subscribe on a chosen call (counted across all consumers) and counts Close.
type stubConsumer struct{ calls, failOn, closed *int }

func (f stubConsumer) Subscribe(string, prabbit.ConsumerHandler) error {
	*f.calls++
	if *f.calls == *f.failOn {
		return errors.New("bind refused")
	}
	return nil
}

func (f stubConsumer) Close() error { *f.closed++; return nil }

func TestRun_ConsumerFailures(t *testing.T) {
	env := func(t *testing.T) func(string) string {
		return envWith(map[string]string{"DB_URL": newDatabase(t, "assurance_consumer")})
	}
	t.Run("create the service consumer", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return nil, errors.New("channel refused")
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.assurance.service")
	})

	t.Run("create the order SLA consumer closes the others", func(t *testing.T) {
		calls, failOn, closed := 0, 0, 0
		orig := newConsumerFunc
		newConsumerFunc = func(_ *amqp.Connection, _, queue string, _ ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			if queue == orderSLAQueue {
				return nil, errors.New("channel refused")
			}
			return stubConsumer{calls: &calls, failOn: &failOn, closed: &closed}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.assurance.order.sla")
		assert.Equal(t, 3, closed)
	})

	t.Run("create the order consumer closes the first", func(t *testing.T) {
		calls, failOn, closed := 0, 0, 0
		orig := newConsumerFunc
		newConsumerFunc = func(_ *amqp.Connection, _, queue string, _ ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			if queue == orderQueue {
				return nil, errors.New("channel refused")
			}
			return stubConsumer{calls: &calls, failOn: &failOn, closed: &closed}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.assurance.order")
		assert.Equal(t, 2, closed, "the consumers that were built are closed")
	})

	for name, tc := range map[string]struct {
		failOn int
		want   string
		closed int
	}{
		"subscribe the service consumer":    {1, "failed to subscribe q.assurance.service to evt.service.order.state.changed", 1},
		"subscribe the alert consumer":      {2, "failed to subscribe q.assurance.service.alert to evt.service.order.jeopardy.alert.created", 2},
		"subscribe the order consumer":      {3, "failed to subscribe q.assurance.order to evt.order.management.held", 3},
		"subscribe the clock to created":    {4, "failed to subscribe q.assurance.order.sla to evt.order.management.created", 4},
		"subscribe the clock to reviewed":   {5, "failed to subscribe q.assurance.order.sla to evt.order.management.reviewed", 4},
		"subscribe the clock to fulfilment": {6, "failed to subscribe q.assurance.order.sla to evt.order.management.fulfilment.changed", 4},
		"subscribe the clock to cancelled":  {7, "failed to subscribe q.assurance.order.sla to evt.order.management.cancelled", 4},
	} {
		t.Run(name, func(t *testing.T) {
			calls, closed := 0, 0
			failOn := tc.failOn
			orig := newConsumerFunc
			newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
				return stubConsumer{calls: &calls, failOn: &failOn, closed: &closed}, nil
			}
			defer func() { newConsumerFunc = orig }()

			err := run(context.Background(), env(t))

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Equal(t, tc.closed, closed, "every consumer built so far is closed")
		})
	}
}

// TestRun_EndToEnd drives the real wiring through the broker: a failed service order and a held
// order each open one ticket (a redelivered event and a service order that did not fail open
// none), a ticket event is announced on ex.domain.assurance for each, resolving a ticket over REST
// publishes evt.troubleticket.resolved exactly once, and an event that can never be processed is
// dead-lettered.
func TestRun_EndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "assurance_e2e")
	purgeSharedQueues(t)
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, envWith(map[string]string{"DB_URL": dbURL, "HTTP_PORT": testProbePort})) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	base := "http://127.0.0.1:" + probePort()

	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()
	// The broker of production declares ex.domain.assurance from definitions.json; the test broker
	// has no definitions, so the test declares it (as the relay's first publish would).
	require.NoError(t, ch.ExchangeDeclare("ex.domain.assurance", "topic", true, false, false, false, nil))
	evq, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(evq.Name, "evt.troubleticket.#", "ex.domain.assurance", false, nil))
	events, err := ch.Consume(evq.Name, "", true, true, false, false, nil)
	require.NoError(t, err)
	nextEvent := func() (string, map[string]any) {
		t.Helper()
		select {
		case d := <-events:
			var body struct {
				TroubleTicket map[string]any `json:"troubleTicket"`
			}
			require.NoError(t, json.Unmarshal(d.Body, &body))
			return d.RoutingKey, body.TroubleTicket
		case <-time.After(30 * time.Second):
			t.Fatal("no event within 30s")
			return "", nil
		}
	}
	noEvent := func(msg string) {
		t.Helper()
		select {
		case d := <-events:
			t.Fatalf("%s: unexpected event %s %s", msg, d.RoutingKey, d.Body)
		case <-time.After(1500 * time.Millisecond):
		}
	}
	send := func(method, path string, body any, out any) int {
		t.Helper()
		var rd io.Reader
		if body != nil {
			raw, err := json.Marshal(body)
			require.NoError(t, err)
			rd = bytes.NewReader(raw)
		}
		req, err := http.NewRequest(method, base+path, rd)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+operatorToken())
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		if out != nil {
			require.NoError(t, json.NewDecoder(resp.Body).Decode(out))
		}
		return resp.StatusCode
	}
	serviceOrder := func(id, state string) []byte {
		raw, err := json.Marshal(map[string]any{"serviceOrder": map[string]any{
			"id": id, "externalId": "po-1", "orderId": "po-1", "sagaId": "saga-1", "customerId": "cust-1", "state": state, "reason": "resource allocation failed: no free port",
		}})
		require.NoError(t, err)
		return raw
	}
	soID := uuid.NewString()

	// The consumer binds its queue asynchronously, so the first event is republished until it is
	// answered (opening is idempotent per service order: the repeats open nothing).
	var key string
	var got map[string]any
	require.Eventually(t, func() bool {
		publishRouted(t, conn, "ex.domain.service", "evt.service.order.state.changed", serviceOrder(soID, "failed"))
		select {
		case d := <-events:
			var body struct {
				TroubleTicket map[string]any `json:"troubleTicket"`
			}
			require.NoError(t, json.Unmarshal(d.Body, &body))
			key, got = d.RoutingKey, body.TroubleTicket
			return true
		case <-time.After(500 * time.Millisecond):
			return false
		}
	}, 30*time.Second, 10*time.Millisecond, "the failed service order opened no ticket")
	assert.Equal(t, "evt.troubleticket.created", key)
	assert.Equal(t, "acknowledged", got["status"])
	assert.Equal(t, "fulfilmentFallout", got["ticketType"])
	assert.Equal(t, soID, got["serviceOrderId"])
	assert.Equal(t, "po-1", got["orderId"])
	ticket := got["id"].(string)

	// A redelivery, a service order that did not fail and an event that can never be processed
	// open nothing.
	publishRouted(t, conn, "ex.domain.service", "evt.service.order.state.changed", serviceOrder(soID, "failed"))
	publishRouted(t, conn, "ex.domain.service", "evt.service.order.state.changed", serviceOrder(uuid.NewString(), "completed"))
	publishRouted(t, conn, "ex.domain.service", "evt.service.order.state.changed", []byte(`{`))
	noEvent("a duplicate, a completed or a malformed event")

	// A held order opens a credit review ticket.
	orderID := uuid.NewString()
	held, err := json.Marshal(map[string]any{"sagaId": uuid.NewString(), "orderId": orderID, "customerId": "cust-2", "reasons": []string{"LOW_SCORE"}})
	require.NoError(t, err)
	publishRouted(t, conn, "ex.domain.order", "evt.order.management.held", held)
	key, got = nextEvent()
	assert.Equal(t, "evt.troubleticket.created", key)
	assert.Equal(t, "creditReview", got["ticketType"])
	assert.Equal(t, orderID, got["orderId"])
	heldTicket := got["id"].(string)
	publishRouted(t, conn, "ex.domain.order", "evt.order.management.held", held)
	noEvent("a redelivered held event")

	// The jeopardy alert of a failed compensating deactivation opens one ticket per compensation; a
	// redelivery, an alert of another type and a malformed one open nothing.
	compID := uuid.NewString()
	alert := func(id, jeopardyType string) []byte {
		raw, err := json.Marshal(map[string]any{"serviceOrderJeopardyAlert": map[string]any{
			"id": id, "jeopardyType": jeopardyType, "exception": "deactivationFailed", "message": "device refused",
			"serviceOrder": map[string]any{"id": soID, "@referredType": "ServiceOrder"}, "serviceOrderItemId": "item-1", "activationExternalId": "act-1",
		}})
		require.NoError(t, err)
		return raw
	}
	publishRouted(t, conn, "ex.domain.service", "evt.service.order.jeopardy.alert.created", alert(compID, "compensationFailed"))
	key, got = nextEvent()
	assert.Equal(t, "evt.troubleticket.created", key)
	assert.Equal(t, "compensationFailed", got["ticketType"])
	assert.Equal(t, "compensationAlert", got["source"])
	assert.Equal(t, soID, got["serviceOrderId"])
	assert.Contains(t, got["description"], "act-1")
	publishRouted(t, conn, "ex.domain.service", "evt.service.order.jeopardy.alert.created", alert(compID, "compensationFailed"))
	publishRouted(t, conn, "ex.domain.service", "evt.service.order.jeopardy.alert.created", alert(uuid.NewString(), "lateStart"))
	publishRouted(t, conn, "ex.domain.service", "evt.service.order.jeopardy.alert.created", []byte(`{`))
	noEvent("a redelivered, another type or a malformed alert")

	var list []map[string]any
	require.Equal(t, http.StatusOK, send(http.MethodGet, "/tmf-api/troubleTicket/v4/troubleTicket?orderId=po-1&source=serviceOrderFailed", nil, &list))
	require.Len(t, list, 1)
	assert.Equal(t, ticket, list[0]["id"])

	// Resolving the ticket announces it: one evt.troubleticket.resolved, however often it is repeated (Order Management resumes a held order from it once).
	path := "/tmf-api/troubleTicket/v4/troubleTicket/" + ticket
	var tk map[string]any
	require.Equal(t, http.StatusConflict, send(http.MethodPatch, path, map[string]any{"status": "closed"}, nil), "a ticket is resolved before it is closed")
	require.Equal(t, http.StatusBadRequest, send(http.MethodPatch, path, map[string]any{"status": "resolved"}, nil), "a resolution needs its text")
	require.Equal(t, http.StatusOK, send(http.MethodPatch, path, map[string]any{"status": "inProgress"}, &tk))
	noEvent("moving a ticket to inProgress")
	require.Equal(t, http.StatusOK, send(http.MethodPatch, path,
		map[string]any{"status": "resolved", "resolution": "new service order placed", "resolutionCode": "retry"}, &tk))
	assert.Equal(t, "resolved", tk["status"])
	key, got = nextEvent()
	assert.Equal(t, "evt.troubleticket.resolved", key)
	assert.Equal(t, ticket, got["id"])
	assert.Equal(t, "retry", got["resolutionCode"])
	assert.Equal(t, "serviceOrderFailed", got["source"])
	assert.Equal(t, soID, got["serviceOrderId"])
	assert.NotEmpty(t, got["resolutionDate"])
	require.Equal(t, http.StatusOK, send(http.MethodPatch, path, map[string]any{"status": "resolved", "resolution": "again"}, nil))
	noEvent("a repeated resolution")

	// A credit review ticket is resolved with the review decision or not at all: a typo is a 400 that
	// names the codes, changes nothing and announces nothing (the held order would stay held).
	heldPath := "/tmf-api/troubleTicket/v4/troubleTicket/" + heldTicket
	var problem map[string]any
	require.Equal(t, http.StatusBadRequest, send(http.MethodPatch, heldPath,
		map[string]any{"status": "resolved", "resolution": "ok", "resolutionCode": "Approved"}, &problem))
	assert.Contains(t, problem["message"], "approved")
	assert.Contains(t, problem["message"], "rejected")
	noEvent("a refused resolution")
	require.Equal(t, http.StatusOK, send(http.MethodGet, heldPath, nil, &tk))
	assert.Equal(t, "acknowledged", tk["status"])
	require.Equal(t, http.StatusOK, send(http.MethodPatch, heldPath,
		map[string]any{"status": "resolved", "resolution": "ok", "resolutionCode": "approved"}, &tk))
	key, got = nextEvent()
	assert.Equal(t, "evt.troubleticket.resolved", key)
	assert.Equal(t, heldTicket, got["id"])
	assert.Equal(t, "approved", got["resolutionCode"])
}

func TestRun_InvalidSLAConfiguration(t *testing.T) {
	err := run(context.Background(), envWith(map[string]string{"ASSURANCE_SLA_RULES": "major=1h"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ASSURANCE_SLA_RULES")

	err = run(context.Background(), envWith(map[string]string{"ASSURANCE_SLA_INTERVAL": "often"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ASSURANCE_SLA_INTERVAL")
}

// TestRun_SLABreachEndToEnd runs the monitor for real with a short rule: a major ticket left open
// breaches after its second and publishes evt.troubleticket.sla.breached once through the broker,
// a major ticket resolved in time never does, and a minor ticket (an hour) is not due.
func TestRun_SLABreachEndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "assurance_sla")
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{
			"DB_URL": dbURL, "HTTP_PORT": testProbePort,
			"ASSURANCE_SLA_RULES": "major/*=2s,minor/*=1h", "ASSURANCE_SLA_INTERVAL": "100ms",
		}))
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	base := "http://127.0.0.1:" + probePort()

	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()
	require.NoError(t, ch.ExchangeDeclare("ex.domain.assurance", "topic", true, false, false, false, nil))
	evq, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(evq.Name, "evt.troubleticket.sla.breached", "ex.domain.assurance", false, nil))
	events, err := ch.Consume(evq.Name, "", true, true, false, false, nil)
	require.NoError(t, err)

	post := func(method, path string, body any) map[string]any {
		t.Helper()
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		req, err := http.NewRequest(method, base+path, bytes.NewReader(raw))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+operatorToken())
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Less(t, resp.StatusCode, 300)
		var out map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		return out
	}
	const path = "/tmf-api/troubleTicket/v4/troubleTicket"
	open := post(http.MethodPost, path, map[string]any{"name": "left open", "severity": "major"})
	assert.NotEmpty(t, open["expectedResolutionDate"], "the due date is on the ticket")
	resolved := post(http.MethodPost, path, map[string]any{"name": "resolved in time", "severity": "major"})
	post(http.MethodPatch, path+"/"+resolved["id"].(string), map[string]any{"status": "resolved", "resolution": "fixed"})
	post(http.MethodPost, path, map[string]any{"name": "not due", "severity": "minor"})

	select {
	case d := <-events:
		var body struct {
			TroubleTicket map[string]any `json:"troubleTicket"`
		}
		require.NoError(t, json.Unmarshal(d.Body, &body))
		assert.Equal(t, open["id"], body.TroubleTicket["id"])
		assert.NotEmpty(t, body.TroubleTicket["slaBreachDate"])
	case <-time.After(30 * time.Second):
		t.Fatal("no breach event within 30s")
	}
	select {
	case d := <-events:
		t.Fatalf("unexpected second breach event %s", d.Body)
	case <-time.After(1500 * time.Millisecond):
	}
	got := post(http.MethodGet, path+"/"+open["id"].(string), nil)
	assert.NotEmpty(t, got["slaBreachDate"])
}
