package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tmf/pkg/health"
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
		postgres.WithDatabase("engagement_db"),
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

	err := run(context.Background(), envWith(map[string]string{"DB_URL": newDatabase(t, "engagement_dial")}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to RabbitMQ")
}

func TestRun_FailsWhenTheHTTPPortIsTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)

	err = run(context.Background(), envWith(map[string]string{"HTTP_PORT": port, "DB_URL": newDatabase(t, "engagement_port")}))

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
	return strings.Replace(testDBURL, "/engagement_db?", "/"+name+"?", 1)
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
		return envWith(map[string]string{"DB_URL": newDatabase(t, "engagement_consumer")})
	}
	t.Run("create consumer", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return nil, errors.New("channel refused")
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.customer.engagement")
	})

	for failOn, key := range map[int]string{
		1: "evt.order.management.created", 2: "evt.order.management.completed", 3: "evt.order.management.held",
		4: "evt.order.management.cancelled", 5: "evt.order.management.reviewed",
	} {
		t.Run("subscribe "+key, func(t *testing.T) {
			calls, failOn := 0, failOn
			orig := newConsumerFunc
			newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
				return fakeConsumer{calls: &calls, failOn: &failOn}, nil
			}
			defer func() { newConsumerFunc = orig }()

			err := run(context.Background(), env(t))

			require.Error(t, err)
			assert.Contains(t, err.Error(), "failed to subscribe q.customer.engagement to "+key)
		})
	}
}

func TestRun_ServesProbesAndShutsDown(t *testing.T) {
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"HTTP_PORT": testProbePort, "DB_URL": newDatabase(t, "engagement_probe")}))
	}()
	port := probePort()

	waitProbe(t, port, "/healthz", http.StatusOK)
	waitProbe(t, port, "/readyz", http.StatusOK)
	cancel()
	require.NoError(t, <-done)
}

func TestMain_RunsUntilSignalled(t *testing.T) {
	t.Setenv("DB_URL", newDatabase(t, "engagement_main"))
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

// TestRun_EndToEnd drives the real wiring: the order events published to ex.domain.order are
// consumed, each order gets one order-created and one order-completed notification, its points
// are accrued once, and everything is readable through the REST API. Redelivered and duplicated
// events change nothing.
func TestRun_EndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "engagement_e2e")
	orderID, sagaID, customer := uuid.NewString(), uuid.NewString(), "cust-"+uuid.NewString()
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

	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	publish := func(key string, payload map[string]any) {
		require.NoError(t, pub.Publish(context.Background(), "ex.domain.order", key, payload))
	}
	created := map[string]any{"sagaId": sagaID, "orderId": orderID, "customerId": customer}
	completed := map[string]any{
		"sagaId": sagaID, "orderId": orderID, "cartId": uuid.NewString(), "customerId": customer,
		"items": []map[string]any{
			{"id": "i1", "offeringId": "off-1", "quantity": 2, "unitAmount": 49.99, "currency": "EUR",
				"itemPrice": []map[string]any{{"priceType": "recurring", "unitPrice": 49.99, "currency": "EUR"}, {"priceType": "oneTime", "unitPrice": 99}}},
			{"id": "i2", "offeringId": "off-2", "unitAmount": 10, "currency": "EUR"},
		},
	}
	getJSON := func(path string, out any) http.Header {
		resp, err := http.Get(base + path)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.NoError(t, json.NewDecoder(resp.Body).Decode(out))
		return resp.Header
	}
	messages := func() []map[string]any {
		var out []map[string]any
		getJSON("/tmf-api/communicationManagement/v4/communicationMessage?receiver.id="+customer, &out)
		return out
	}
	accounts := func() []map[string]any {
		var out []map[string]any
		getJSON("/tmf-api/loyaltyManagement/v4/loyaltyAccount?relatedParty.id="+customer, &out)
		return out
	}

	// The queue is bound by the consumer asynchronously: an event published before that is dropped,
	// so the events are republished until both notifications exist (every step is idempotent).
	require.Eventually(t, func() bool {
		publish("evt.order.management.created", created)
		publish("evt.order.management.completed", completed)
		return len(messages()) == 2 && len(accounts()) == 1
	}, 30*time.Second, 500*time.Millisecond, "the notifications and the account were not created")

	// Duplicates and redeliveries change nothing.
	for i := 0; i < 3; i++ {
		publish("evt.order.management.created", created)
		publish("evt.order.management.completed", completed)
	}
	// An event of another type is not consumed.
	publish(prabbit.EvtOrderSagaStatusChanged, map[string]any{"orderId": orderID, "status": "COMPLETED"})
	time.Sleep(2 * time.Second)

	got := messages()
	require.Len(t, got, 2, "one notification per order and type, however often the events are delivered")
	byType := map[string]map[string]any{}
	for _, m := range got {
		byType[m["type"].(string)] = m
	}
	require.Contains(t, byType, "orderCreated")
	require.Contains(t, byType, "orderCompleted")
	for _, m := range got {
		assert.Equal(t, "completed", m["state"], "the mock channel took it")
		assert.Equal(t, "log", m["messageType"])
		assert.NotEmpty(t, m["sendTime"])
		assert.Equal(t, []any{map[string]any{"name": "orderId", "value": orderID}}, m["characteristic"])
	}

	acc := accounts()
	require.Len(t, acc, 1)
	assert.Equal(t, map[string]any{"amount": float64(109), "unit": "point"}, acc[0]["balance"],
		"floor(2 x 49.99 + 10) = 109 points, once: the one-time fee earns nothing")
	var one map[string]any
	getJSON(acc[0]["href"].(string), &one)
	assert.Equal(t, acc[0]["id"], one["id"])
	var msg map[string]any
	getJSON(byType["orderCreated"]["href"].(string), &msg)
	assert.Equal(t, "orderCreated", msg["type"])

	// Held, cancelled and rejected orders. The held, cancelled and reviewed events carry the order's
	// customerId (a held order has no earlier message to resolve it from). Results that change nothing for the
	// customer (an approval, a repeated cancel, an unknown order) send nothing.
	cancelOrder, heldOrder := uuid.NewString(), uuid.NewString()
	createdCancel := map[string]any{"sagaId": sagaID, "orderId": cancelOrder, "customerId": customer}
	cancelled := map[string]any{"sagaId": sagaID, "orderId": cancelOrder, "customerId": customer, "result": "cancelled"}
	held := map[string]any{"sagaId": sagaID, "orderId": heldOrder, "customerId": customer, "reasons": []string{"credit"}}
	rejected := map[string]any{"sagaId": sagaID, "orderId": heldOrder, "customerId": customer, "decision": "rejected", "result": "applied"}
	require.Eventually(t, func() bool {
		publish("evt.order.management.created", createdCancel)
		publish("evt.order.management.cancelled", cancelled)
		publish("evt.order.management.held", held)
		publish("evt.order.management.reviewed", rejected)
		return len(messages()) == 6
	}, 30*time.Second, 500*time.Millisecond, "the cancelled, held and rejected notifications were not created")
	for i := 0; i < 2; i++ {
		publish("evt.order.management.cancelled", map[string]any{"orderId": cancelOrder, "result": "already_cancelled"})
		publish("evt.order.management.cancelled", map[string]any{"orderId": uuid.NewString(), "result": "not_found"})
		publish("evt.order.management.reviewed", map[string]any{"orderId": heldOrder, "decision": "approved", "result": "applied"})
		publish("evt.order.management.reviewed", map[string]any{"orderId": heldOrder, "decision": "rejected", "result": "conflict"})
		publish("evt.order.management.held", held)
	}
	time.Sleep(2 * time.Second)
	types := map[string]int{}
	for _, m := range messages() {
		types[m["type"].(string)]++
		assert.Equal(t, "completed", m["state"])
	}
	assert.Equal(t, map[string]int{
		"orderCreated": 2, "orderCompleted": 1, "orderCancelled": 1, "orderHeld": 1, "orderRejected": 1,
	}, types)

	var otherCustomer []map[string]any
	getJSON("/tmf-api/communicationManagement/v4/communicationMessage?receiver.id=someone-else", &otherCustomer)
	assert.Empty(t, otherCustomer)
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
			"DB_URL": newDatabase(t, "engagement_loss"), "RABBITMQ_URL": url, "HTTP_PORT": testProbePort,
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
		q, err := ch.QueueDeclarePassive("q.customer.engagement", true, false, false, false, nil)
		if err != nil {
			return -1
		}
		_ = ch.Close()
		return q.Consumers
	}
	waitConsumers := func() {
		t.Helper()
		require.Eventually(t, func() bool { return consumers() == 1 }, 60*time.Second, 200*time.Millisecond,
			"the engagement queue must have a consumer")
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
