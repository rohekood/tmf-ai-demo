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
)

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

// runTests starts the containers and runs the tests. The containers are terminated by defers,
// so one that already started is cleaned up even when the other fails to start.
func runTests(m *testing.M) int {
	ctx := context.Background()

	pgContainer, err := postgres.Run(ctx,
		"postgres:15",
		postgres.WithDatabase("ordering_db"),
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

	err := run(context.Background(), envWith(map[string]string{"DB_URL": newDatabase(t, "ordering_dial")}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to RabbitMQ")
}

func TestRun_FailsWhenTheHTTPPortIsTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)

	err = run(context.Background(), envWith(map[string]string{"HTTP_PORT": port, "DB_URL": newDatabase(t, "ordering_port")}))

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
	return strings.Replace(testDBURL, "/ordering_db?", "/"+name+"?", 1)
}

// fakeConsumer fails Subscribe on a chosen call (counted across all consumers).
type fakeConsumer struct{ calls, failOn *int }

func (f fakeConsumer) Subscribe(string, prabbit.ConsumerHandler) error {
	*f.calls++
	if *f.calls == *f.failOn {
		return errors.New("bind refused")
	}
	return nil
}
func (fakeConsumer) Close() error { return nil }

func TestRun_ConsumerFailures(t *testing.T) {
	env := func(t *testing.T) func(string) string {
		return envWith(map[string]string{"DB_URL": newDatabase(t, "ordering_consumer")})
	}
	t.Run("create consumer", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return nil, errors.New("channel refused")
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.service.ordering")
	})

	t.Run("subscribe", func(t *testing.T) {
		calls, failOn := 0, 1
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return fakeConsumer{calls: &calls, failOn: &failOn}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to subscribe q.service.ordering to cmd.service.order.create")
	})
}

func TestRun_ServesProbesAndShutsDown(t *testing.T) {
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"HTTP_PORT": testProbePort, "DB_URL": newDatabase(t, "ordering_probe")}))
	}()
	port := probePort()

	waitProbe(t, port, "/healthz", http.StatusOK)
	waitProbe(t, port, "/readyz", http.StatusOK)
	cancel()
	require.NoError(t, <-done)
}

func TestMain_RunsUntilSignalled(t *testing.T) {
	t.Setenv("DB_URL", newDatabase(t, "ordering_main"))
	t.Setenv("RABBITMQ_URL", testRabbitURL)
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
// processed is dead-lettered.
func TestRun_EndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "ordering_e2e")
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"DB_URL": dbURL, "HTTP_PORT": testProbePort}))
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
	// The consumer's queue is declared with the consumer; the events are collected on a queue of
	// the test's own bound to the exchange the relay publishes to.
	require.Eventually(t, func() bool {
		return ch.ExchangeDeclarePassive("ex.domain.service", "topic", true, false, false, false, nil) == nil
	}, 30*time.Second, 100*time.Millisecond, "the exchange must exist once the service runs")
	evq, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(evq.Name, "evt.service.order.#", "ex.domain.service", false, nil))
	events, err := ch.Consume(evq.Name, "", true, true, false, false, nil)
	require.NoError(t, err)
	decode := func(d amqp.Delivery) (string, map[string]any) {
		var body struct {
			ServiceOrder map[string]any `json:"serviceOrder"`
		}
		require.NoError(t, json.Unmarshal(d.Body, &body))
		return d.RoutingKey, body.ServiceOrder
	}
	nextEvent := func() (string, map[string]any) {
		t.Helper()
		select {
		case d := <-events:
			return decode(d)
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
	command := func(payload any) {
		t.Helper()
		body, err := json.Marshal(payload)
		require.NoError(t, err)
		require.NoError(t, ch.PublishWithContext(context.Background(), "ex.domain.service", "cmd.service.order.create", false, false,
			amqp.Publishing{ContentType: "application/json", Body: body}))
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
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		if out != nil {
			require.NoError(t, json.NewDecoder(resp.Body).Decode(out))
		}
		return resp.StatusCode
	}
	decomposed := func(external string) map[string]any {
		return map[string]any{
			"externalId": external, "orderId": external, "sagaId": "saga-1", "customerId": "cust-1",
			"serviceOrderItem": []map[string]any{
				{"id": "i1.1", "action": "add", "productOrderItemId": "i1", "offeringId": "PO_FIBER",
					"service":               map[string]any{"serviceSpecification": map[string]any{"id": "CFS_HSI", "@referredType": "CustomerFacingServiceSpecification"}, "serviceCharacteristic": []map[string]any{{"name": "ProfileID", "value": "PROFILE_1G_GOLD"}}},
					"orderItemRelationship": []map[string]any{{"relationshipType": "reliesOn", "orderItem": map[string]any{"id": "i1.2"}}}},
				{"id": "i1.2", "action": "add", "productOrderItemId": "i1",
					"service": map[string]any{"serviceSpecification": map[string]any{"id": "RFS_GPON", "@referredType": "ResourceFacingServiceSpecification"}}},
			},
		}
	}
	ext := "po-" + uuid.NewString()

	// The queue is bound by the consumer asynchronously, so the first command is republished until
	// it is answered (the order is idempotent per external id: the repeats store nothing).
	var key string
	var got map[string]any
	require.Eventually(t, func() bool {
		command(decomposed(ext))
		select {
		case d := <-events:
			key, got = decode(d)
			return true
		case <-time.After(500 * time.Millisecond):
			return false
		}
	}, 30*time.Second, 10*time.Millisecond, "the create command was not answered")
	assert.Equal(t, "evt.service.order.state.changed", key)
	assert.Equal(t, "acknowledged", got["state"])
	assert.NotContains(t, got, "previousState")
	id := got["id"].(string)

	// A duplicate command, and one that can never be processed, change and announce nothing.
	command(decomposed(ext))
	command(map[string]any{"externalId": ""})
	noEvent("a duplicate or invalid command")
	var list []map[string]any
	require.Equal(t, http.StatusOK, send(http.MethodGet, "/tmf-api/serviceOrdering/v4/serviceOrder?externalId="+ext, nil, &list))
	require.Len(t, list, 1)
	assert.Equal(t, "acknowledged", list[0]["state"])
	items := list[0]["serviceOrderItem"].([]any)
	require.Len(t, items, 2)
	assert.Equal(t, "RFS_GPON", items[1].(map[string]any)["service"].(map[string]any)["serviceSpecification"].(map[string]any)["id"])

	order := "/tmf-api/serviceOrdering/v4/serviceOrder/" + id
	var o map[string]any
	require.Equal(t, http.StatusOK, send(http.MethodPatch, order, map[string]any{"state": "inProgress"}, &o))
	assert.Equal(t, "inProgress", o["state"])
	key, got = nextEvent()
	assert.Equal(t, "inProgress", got["state"])
	assert.Equal(t, "acknowledged", got["previousState"])

	// Repeating a move, a move the machine forbids and a cancellation after the start announce nothing.
	require.Equal(t, http.StatusOK, send(http.MethodPatch, order, map[string]any{"state": "inProgress"}, nil))
	require.Equal(t, http.StatusConflict, send(http.MethodPatch, order, map[string]any{"state": "cancelled"}, nil))
	require.Equal(t, http.StatusConflict, send(http.MethodPost, "/tmf-api/serviceOrdering/v4/cancelServiceOrder", map[string]any{"serviceOrder": map[string]any{"id": id}}, nil))
	noEvent("a repeated or forbidden move")

	require.Equal(t, http.StatusOK, send(http.MethodPatch, order, map[string]any{"state": "completed"}, &o))
	key, got = nextEvent()
	assert.Equal(t, "evt.service.order.state.changed", key)
	assert.Equal(t, "completed", got["state"])
	assert.Equal(t, "inProgress", got["previousState"])
	assert.NotEmpty(t, got["completionDate"])
	assert.Equal(t, "completed", o["serviceOrderItem"].([]any)[0].(map[string]any)["state"])

	// A second order is cancelled before it starts.
	command(decomposed("po-" + uuid.NewString()))
	_, got = nextEvent()
	second := got["id"].(string)
	var cancelled map[string]any
	require.Equal(t, http.StatusCreated, send(http.MethodPost, "/tmf-api/serviceOrdering/v4/cancelServiceOrder",
		map[string]any{"serviceOrder": map[string]any{"id": second}, "cancellationReason": "customer cancelled"}, &cancelled))
	assert.Equal(t, "done", cancelled["state"], "the cancel task is a TMF641 task state; the order's own state is cancelled")
	assert.NotContains(t, cancelled, "href", "the task is not stored, so it has no link")
	_, got = nextEvent()
	assert.Equal(t, "cancelled", got["state"])
	assert.Equal(t, "customer cancelled", got["cancellationReason"])
}

// The production failure: the broker drops the service's connections while it runs. The consumer
// is rebuilt on the reconnected connection and readiness follows the outage. Runs against a broker
// this test owns: close_all_connections drops every client connection on it.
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
			"DB_URL": newDatabase(t, "ordering_loss"), "RABBITMQ_URL": url, "HTTP_PORT": testProbePort,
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
		q, err := ch.QueueDeclarePassive("q.service.ordering", true, false, false, false, nil)
		if err != nil {
			return -1
		}
		_ = ch.Close()
		return q.Consumers
	}
	waitConsumers := func() {
		t.Helper()
		require.Eventually(t, func() bool { return consumers() == 1 }, 60*time.Second, 200*time.Millisecond,
			"the ordering queue must have a consumer")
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

func TestRun_InvalidOutboxRetention(t *testing.T) {
	err := run(context.Background(), envWith(map[string]string{"SERVICE_ORDERING_OUTBOX_RETENTION": "soon"}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "SERVICE_ORDERING_OUTBOX_RETENTION")
}

func TestRun_PublisherFails(t *testing.T) {
	orig := newPublisher
	newPublisher = func(string) (prabbit.Publisher, error) { return nil, errors.New("broker refused") }
	defer func() { newPublisher = orig }()

	err := run(context.Background(), envWith(map[string]string{"DB_URL": newDatabase(t, "ordering_publisher")}))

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
		done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "ordering_pruner"), "HTTP_PORT": testProbePort}))
	}()

	select {
	case <-ran:
	case <-time.After(60 * time.Second):
		t.Fatal("the pruner did not start")
	}
	cancel()
	require.NoError(t, <-done)
}
