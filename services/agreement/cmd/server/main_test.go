package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tmf/pkg/porttest"
	prabbit "tmf/pkg/rabbitmq"
	"tmf/services/agreement/internal/adapter/health"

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
	if err := os.Chdir("../../"); err != nil {
		log.Printf("Failed to chdir: %v", err)
		return 1
	}

	ctx := context.Background()

	pgContainer, err := postgres.Run(ctx,
		"postgres:15",
		postgres.WithDatabase("agreement_db"),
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

	defaultHealthPort = testProbePort
	listenProbes = kernelAssignedPort(listenProbes)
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

func TestRun_RejectsAnInvalidHealthPortBeforeConnecting(t *testing.T) {
	err := run(context.Background(), func(k string) string {
		switch k {
		case "DB_URL":
			return "postgres://unreachable.invalid/db"
		case "HTTP_PORT":
			return "0"
		}
		return ""
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid HTTP_PORT")
}

func TestRun_FailsWhenTheHealthPortIsTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)

	err = run(context.Background(), func(k string) string {
		if k == "HTTP_PORT" {
			return port
		}
		return testEnv(k)
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to start http server")
}

func TestMainExecution(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(500 * time.Millisecond)
		cancel()
	}()

	err := run(ctx, func(k string) string {
		if k == "DB_URL" {
			return testDBURL
		}
		if k == "RABBITMQ_URL" {
			return testRabbitURL
		}
		return ""
	})

	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
}

func TestRun_NoDBURL(t *testing.T) {
	err := run(context.Background(), func(k string) string { return "" })
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
}

func TestRun_BadDBURL(t *testing.T) {
	err := run(context.Background(), func(k string) string {
		if k == "DB_URL" {
			return "postgres://invalid:invalid@localhost:5432/invalid?sslmode=disable"
		}
		return ""
	})
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
}

func TestRun_BadRabbitURL(t *testing.T) {
	err := run(context.Background(), func(k string) string {
		if k == "DB_URL" {
			return testDBURL
		}
		if k == "RABBITMQ_URL" {
			return "amqp://invalid:invalid@localhost:5672/"
		}
		return ""
	})
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
}

func TestMain_Signal(t *testing.T) {
	_ = os.Setenv("DB_URL", testDBURL)
	_ = os.Setenv("RABBITMQ_URL", testRabbitURL)

	go func() {
		time.Sleep(500 * time.Millisecond)
		p, err := os.FindProcess(os.Getpid())
		if err == nil {
			_ = p.Signal(os.Interrupt)
		}
	}()

	main()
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

func TestMain_FatalErrorExitsWithOne(t *testing.T) {
	t.Setenv("DB_URL", "")
	code := -1
	orig := exit
	exit = func(c int) { code = c }
	defer func() { exit = orig }()

	main()

	assert.Equal(t, 1, code, "main must exit non-zero when run fails")
}

var dbCounter atomic.Int64

// newDatabase creates an empty, uniquely named database on the test Postgres and returns its
// URL. The name is prefix plus a per-process counter and a random suffix, so repeated runs
// (-count>1) and parallel tests never collide; the database is dropped on cleanup.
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
	return strings.Replace(testDBURL, "/agreement_db?", "/"+name+"?", 1)
}

func TestRun_MigrationSourceMissing(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(t.TempDir()))
	defer func() { require.NoError(t, os.Chdir(wd)) }()

	err = run(context.Background(), testEnv)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to initialize migrations")
}

func TestRun_MigrationUpFails(t *testing.T) {
	url := newDatabase(t, "conflicting")
	db, err := gorm.Open(gormPostgres.Open(url), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()
	// A pre-existing table makes the first migration fail with "already exists".
	require.NoError(t, db.Exec("CREATE TABLE agreements (id int)").Error)

	err = run(context.Background(), func(k string) string {
		if k == "DB_URL" {
			return url
		}
		return testEnv(k)
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to run migrations")
}

func TestRun_RabbitDialFails(t *testing.T) {
	orig := dialRabbit
	dialRabbit = func(string) (*amqp.Connection, error) { return nil, errors.New("broker down") }
	defer func() { dialRabbit = orig }()

	err := run(context.Background(), testEnv)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to RabbitMQ")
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
	t.Run("create consumer", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return nil, errors.New("channel refused")
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), testEnv)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.agreement")
	})

	t.Run("subscribe", func(t *testing.T) {
		calls, failOn := 0, 1
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return fakeConsumer{calls: &calls, failOn: &failOn}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), testEnv)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to subscribe q.agreement to evt.order.saga.status.changed")
	})
}

func TestRun_ServesProbes(t *testing.T) {
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, func(k string) string {
			if k == "HTTP_PORT" {
				return testProbePort
			}
			return testEnv(k)
		})
	}()
	port := probePort()

	waitProbe(t, port, "/healthz", http.StatusOK)
	waitProbe(t, port, "/readyz", http.StatusOK)
	cancel()
	require.NoError(t, <-done)
}

// TestRun_CreatesTheAgreementEndToEnd drives the real wiring: evt.order.saga.status.changed
// published to ex.domain.order is consumed, the order is read from a stand-in Order Management, and
// the agreement is served by the TMF651 REST API, linked to the order, then signed with a PATCH.
// Non-COMPLETED events and redeliveries create nothing.
func TestRun_CreatesTheAgreementEndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "agreement_e2e")
	orderID, sagaID, customer := uuid.NewString(), uuid.NewString(), "cust-"+uuid.NewString()
	var corr atomic.Value
	orders := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tmf-api/productOrderingManagement/v4/productOrder/"+orderID {
			http.NotFound(w, r)
			return
		}
		corr.Store(r.Header.Get(prabbit.HeaderCorrelationID))
		_, _ = fmt.Fprintf(w, `{"id":%q,"externalId":%q,"state":"acknowledged",
			"relatedParty":[{"id":%q,"role":"customer"}],
			"productOrderItem":[{"id":"i1","offeringId":"off-1","quantity":2},{"id":"i2","offeringId":"off-2"}]}`,
			orderID, sagaID, customer)
	}))
	defer orders.Close()
	env := func(k string) string {
		switch k {
		case "DB_URL":
			return dbURL
		case "HTTP_PORT":
			return testProbePort
		case "ORDER_MANAGEMENT_URL":
			return orders.URL
		case "AGREEMENT_VALIDITY":
			return "48h"
		}
		return testEnv(k)
	}
	probePort := boundProbePort(t)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, env) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	port := probePort()

	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	pubCtx := context.WithValue(context.Background(), prabbit.Key(prabbit.HeaderCorrelationID), "corr-agreement")
	publish := func(status string) {
		_ = pub.Publish(pubCtx, "ex.domain.order", prabbit.EvtOrderSagaStatusChanged, map[string]any{
			"sagaId": sagaID, "cartId": uuid.NewString(), "status": status, "currentStep": "ORDER_CREATION", "orderId": orderID,
		})
	}
	base := "http://127.0.0.1:" + port + "/tmf-api/agreementManagement/v4/agreement"
	list := func() []map[string]any {
		resp, err := http.Get(base + "?productOrder.id=" + orderID)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var out []map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		return out
	}

	// The queue is provisioned by the consumer asynchronously: an event published before it is
	// bound is dropped, so it is republished until the agreement appears (the creation is idempotent).
	publish("IN_PROGRESS")
	require.Eventually(t, func() bool {
		publish("COMPLETED")
		return len(list()) == 1
	}, 30*time.Second, 500*time.Millisecond, "the agreement of the completed order was not created")

	// Redeliveries create nothing more, and an ignored status is not a failure.
	publish("COMPLETED")
	publish("FAILED")
	time.Sleep(2 * time.Second)
	agreements := list()
	require.Len(t, agreements, 1, "one agreement per order, however often the event is delivered")
	assert.Equal(t, "corr-agreement", corr.Load(), "the correlation id reaches Order Management")

	a := agreements[0]
	assert.Equal(t, "Agreement", a["@type"])
	assert.Equal(t, "inProgress", a["status"])
	assert.Equal(t, []any{map[string]any{"id": customer, "role": "customer"}}, a["engagedParty"])
	assert.Equal(t, orderID, a["productOrder"].(map[string]any)["id"])
	assert.Len(t, a["agreementItem"], 2)
	assert.Equal(t, []any{map[string]any{"state": "awaiting"}}, a["agreementAuthorization"])
	validFor := a["validFor"].(map[string]any)
	start, err := time.Parse(time.RFC3339, validFor["startDateTime"].(string))
	require.NoError(t, err)
	end, err := time.Parse(time.RFC3339, validFor["endDateTime"].(string))
	require.NoError(t, err)
	assert.Equal(t, 48*time.Hour, end.Sub(start), "AGREEMENT_VALIDITY sets the validity")

	href := "http://127.0.0.1:" + port + a["href"].(string)
	patch := func(body string) (int, map[string]any) {
		req, err := http.NewRequest(http.MethodPatch, href, strings.NewReader(body))
		require.NoError(t, err)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		var out map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		return resp.StatusCode, out
	}
	status, signed := patch(`{"agreementAuthorization":[{"state":"signed","signatureRepresentation":"written"}]}`)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, "approved", signed["status"])
	auth := signed["agreementAuthorization"].([]any)[0].(map[string]any)
	assert.Equal(t, "signed", auth["state"])
	assert.Equal(t, "written", auth["signatureRepresentation"])
	assert.NotEmpty(t, auth["date"])

	status, _ = patch(`{"agreementAuthorization":[{"state":"declined"}]}`)
	assert.Equal(t, http.StatusConflict, status, "a signed agreement cannot be declined")
	status, _ = patch(`{"agreementAuthorization":[{"state":"signed"}]}`)
	assert.Equal(t, http.StatusOK, status, "answering the same way again is harmless")
}

// The production failure: the broker drops the service's connections while it runs. The service
// must keep working afterwards, not just stay up: the consumers are rebuilt on the reconnected
// connection (every queue has a consumer again) and readiness follows the outage. Runs against a
// broker this test owns: close_all_connections drops every client connection on it.
func TestRun_ResumesConsumingAfterBrokerConnectionLoss(t *testing.T) {
	ctx := context.Background()
	rmq, err := rabbitmq.Run(ctx, "rabbitmq:3.12-management-alpine")
	require.NoError(t, err)
	t.Cleanup(func() { _ = rmq.Terminate(ctx) })
	url, err := rmq.AmqpURL(ctx)
	require.NoError(t, err)

	oldDelay := rabbitRetryDelay
	// Long enough that the readiness check can observe the reconnect window.
	rabbitRetryDelay = 750 * time.Millisecond
	t.Cleanup(func() { rabbitRetryDelay = oldDelay })
	probePort := boundProbePort(t)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(runCtx, func(k string) string {
			switch k {
			case "DB_URL":
				return testDBURL
			case "RABBITMQ_URL":
				return url
			case "HTTP_PORT":
				return testProbePort
			}
			return ""
		})
	}()
	port := probePort()

	// consumerCount reports the consumers on a queue, -1 while it does not exist.
	consumerCount := func(conn *amqp.Connection, queue string) int {
		ch, err := conn.Channel()
		require.NoError(t, err)
		q, err := ch.QueueDeclarePassive(queue, true, false, false, false, nil)
		if err != nil {
			return -1 // the failed passive declare closed ch
		}
		_ = ch.Close()
		return q.Consumers
	}
	waitConsumers := func() {
		t.Helper()
		require.Eventually(t, func() bool {
			conn, err := amqp.Dial(url)
			if err != nil {
				return false
			}
			defer func() { _ = conn.Close() }()
			return consumerCount(conn, "q.agreement") == 1
		}, 60*time.Second, 200*time.Millisecond, "the agreement queue must have a consumer")
	}

	waitConsumers()
	waitProbe(t, port, "/readyz", http.StatusOK)

	code, _, err := rmq.Exec(ctx, []string{"rabbitmqctl", "close_all_connections", "test"})
	require.NoError(t, err)
	require.Equal(t, 0, code)

	// While the supervisor rebuilds the connection the service is not ready but stays alive: a
	// broker outage must not make the orchestrator kill the pod.
	waitProbe(t, port, "/readyz", http.StatusServiceUnavailable)
	assert.Equal(t, http.StatusOK, probeStatus(port, "/healthz"))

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

func TestRun_RejectsAnInvalidReconcileInterval(t *testing.T) {
	for _, v := range []string{"soon", "0s", "-5s"} {
		env := func(k string) string {
			if k == "RECONCILE_INTERVAL" {
				return v
			}
			return testEnv(k)
		}
		err := run(context.Background(), env)
		require.Error(t, err, v)
		assert.Contains(t, err.Error(), "RECONCILE_INTERVAL", v)
	}
}

func TestRun_RejectsAnInvalidAgreementValidity(t *testing.T) {
	for _, v := range []string{"forever", "0s", "-5h"} {
		env := func(k string) string {
			if k == "AGREEMENT_VALIDITY" {
				return v
			}
			return testEnv(k)
		}
		err := run(context.Background(), env)
		require.Error(t, err, v)
		assert.Contains(t, err.Error(), "AGREEMENT_VALIDITY", v)
	}
}

func TestRun_RejectsAnInvalidPendingOrderTTL(t *testing.T) {
	for _, v := range []string{"later", "0s", "-5h"} {
		env := func(k string) string {
			if k == "PENDING_ORDER_TTL" {
				return v
			}
			return testEnv(k)
		}
		err := run(context.Background(), env)
		require.Error(t, err, v)
		assert.Contains(t, err.Error(), "PENDING_ORDER_TTL", v)
	}
}

// The outage the reconciler exists for: the order was recorded as pending (its event failed and
// was dead-lettered while Order Management was down), no event will ever come again, and the
// agreement must appear once Order Management answers.
func TestRun_ReconcilesPendingOrders(t *testing.T) {
	dbURL := newDatabase(t, "agreement_reconcile")
	orderID, customer := uuid.NewString(), "cust-"+uuid.NewString()
	var up atomic.Bool
	orders := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !up.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprintf(w, `{"id":%q,"relatedParty":[{"id":%q,"role":"customer"}],
			"productOrderItem":[{"id":"i1","offeringId":"off-1"}]}`, orderID, customer)
	}))
	defer orders.Close()
	env := func(k string) string {
		switch k {
		case "DB_URL":
			return dbURL
		case "HTTP_PORT":
			return testProbePort
		case "ORDER_MANAGEMENT_URL":
			return orders.URL
		case "RECONCILE_INTERVAL":
			return "100ms"
		case "PENDING_ORDER_TTL":
			return "1h"
		}
		return testEnv(k)
	}
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, env) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	port := probePort()
	waitProbe(t, port, "/readyz", http.StatusOK)

	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()
	require.NoError(t, db.Exec("INSERT INTO pending_orders (order_id) VALUES (?)", orderID).Error)

	count := func(table string) (n int64) {
		require.NoError(t, db.Raw("SELECT count(*) FROM "+table+" WHERE order_id = ?", orderID).Scan(&n).Error)
		return n
	}
	time.Sleep(500 * time.Millisecond)
	assert.Zero(t, count("agreements"), "nothing is created while Order Management is down")
	assert.EqualValues(t, 1, count("pending_orders"), "the order stays pending")

	up.Store(true)
	require.Eventually(t, func() bool { return count("agreements") == 1 && count("pending_orders") == 0 },
		30*time.Second, 100*time.Millisecond, "the pending order was not reconciled")
}
