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
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tmf/pkg/health"
	"tmf/pkg/outbox"
	"tmf/pkg/porttest"
	prabbit "tmf/pkg/rabbitmq"
	"tmf/services/order-decomposition/internal/adapter/worker"
	"tmf/services/order-decomposition/internal/core/domain"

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
	testDBURL      string
	testRabbitURL  string
	testCatalogURL string
)

// seededCatalog is the service catalog as services/service-catalog seeds it, as its REST API
// lists it (the initial load of the replica).
const seededCatalog = `[
 {"id":"CFS_HSI","name":"High Speed Internet CFS","@type":"CustomerFacingServiceSpecification","lifecycleStatus":"Active",
  "lastUpdate":"2026-12-24T09:00:00Z",
  "serviceSpecCharacteristic":[{"name":"ProfileID"},{"name":"VlanID"},{"name":"QoS"},{"name":"SiteID"}],
  "serviceSpecRelationship":[{"id":"RFS_GPON","relationshipType":"dependency","role":"RFS"}],
  "productOffering":[{"id":"PO_FIBER_1G_BUNDLE"},{"id":"PO_FIBER_SERVICE"}]},
 {"id":"RFS_GPON","name":"GPON Port Service","@type":"ResourceFacingServiceSpecification","lifecycleStatus":"Active",
  "lastUpdate":"2026-12-24T09:00:00Z","serviceSpecCharacteristic":[{"name":"OltID"}],"serviceSpecRelationship":[],"productOffering":[]},
 {"id":"RFS_CPE","name":"Customer Premises Equipment Service","@type":"ResourceFacingServiceSpecification","lifecycleStatus":"Active",
  "lastUpdate":"2026-12-25T09:00:00Z","serviceSpecCharacteristic":[{"name":"DeviceModel"}],"serviceSpecRelationship":[],
  "productOffering":[{"id":"PO_WIFI6_ROUTER"}]}
]`

// catalogHandler serves seededCatalog the way the service catalog lists it.
func catalogHandler(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("X-Total-Count", "3")
	_, _ = w.Write([]byte(seededCatalog))
}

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
		postgres.WithDatabase("order_decomposition_db"),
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

	catalog := httptest.NewServer(http.HandlerFunc(catalogHandler))
	defer catalog.Close()
	testCatalogURL = catalog.URL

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
		if k == "SERVICE_CATALOG_URL" {
			return testCatalogURL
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
	_ = os.Setenv("SERVICE_CATALOG_URL", testCatalogURL)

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
	case "SERVICE_CATALOG_URL":
		return testCatalogURL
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
	return strings.Replace(testDBURL, "/order_decomposition_db?", "/"+name+"?", 1)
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
	require.NoError(t, db.Exec("CREATE TABLE decompositions (id int)").Error)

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
		assert.Contains(t, err.Error(), "failed to create consumer q.order.decomposition")
	})

	t.Run("create the catalog consumer", func(t *testing.T) {
		calls := 0
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			calls++
			if calls == 2 {
				return nil, errors.New("channel refused")
			}
			return fakeConsumer{calls: new(int), failOn: new(int)}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), testEnv)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.order.decomposition.catalog")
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
		assert.Contains(t, err.Error(), "failed to subscribe q.order.decomposition to evt.order.management.completed")
	})

	t.Run("subscribe the termination", func(t *testing.T) {
		calls, failOn := 0, 2
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return fakeConsumer{calls: &calls, failOn: &failOn}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), testEnv)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to subscribe q.order.decomposition to evt.order.management.termination.requested")
	})

	t.Run("subscribe the catalog events", func(t *testing.T) {
		calls, failOn := 0, 3
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return fakeConsumer{calls: &calls, failOn: &failOn}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), testEnv)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to subscribe q.order.decomposition.catalog to evt.service.specification.")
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
			return consumerCount(conn, "q.order.decomposition") == 1
		}, 60*time.Second, 200*time.Millisecond, "the decomposition queue must have a consumer")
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

func TestRun_PublisherFails(t *testing.T) {
	orig := newPublisher
	newPublisher = func(string) (prabbit.Publisher, error) { return nil, errors.New("publisher refused") }
	defer func() { newPublisher = orig }()

	err := run(context.Background(), testEnv)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create publisher")
}

func TestRun_RejectsAnInvalidOutboxRetention(t *testing.T) {
	for _, v := range []string{"soon", "0s", "-1h"} {
		err := run(context.Background(), func(k string) string {
			if k == "ORDER_DECOMPOSITION_OUTBOX_RETENTION" {
				return v
			}
			return testEnv(k)
		})
		require.Error(t, err, v)
		assert.Contains(t, err.Error(), "invalid ORDER_DECOMPOSITION_OUTBOX_RETENTION")
	}
}

type fakeLoader struct {
	failures  int
	calls     int
	resyncs   atomic.Int32
	resyncErr error
}

func (f *fakeLoader) SpecificationChanged(context.Context, domain.ServiceSpec) error { return nil }
func (f *fakeLoader) SpecificationDeleted(context.Context, string, time.Time) error  { return nil }
func (f *fakeLoader) Resync(context.Context) error {
	f.resyncs.Add(1)
	if f.resyncErr != nil {
		return f.resyncErr
	}
	return nil
}
func (f *fakeLoader) EnsureLoaded(context.Context) error {
	f.calls++
	if f.calls <= f.failures {
		return errors.New("catalog unreachable")
	}
	return nil
}

func TestLoadCatalog_RetriesUntilTheCatalogAnswers(t *testing.T) {
	uc := &fakeLoader{failures: 2}

	loadCatalog(context.Background(), uc, time.Millisecond)

	assert.Equal(t, 3, uc.calls)
}

func TestLoadCatalog_StopsWhenTheContextEnds(t *testing.T) {
	uc := &fakeLoader{failures: 1 << 30}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); loadCatalog(ctx, uc, time.Hour) }()

	cancel()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("loadCatalog kept retrying after its context ended")
	}
}

// waitsFor runs the service with the background loop replaced by a stub (via set) and checks that
// run waits for it before returning, so a tick cannot hit the closed pool or publisher. The order
// is on channels: the stub, once its context ends, blocks until the test releases it, and the test
// releases it only after seeing run still not returning for a settle period.
func waitsFor(t *testing.T, name string, set func(started, ctxEnded, release chan struct{}) func()) {
	t.Helper()
	started, ctxEnded, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer set(started, ctxEnded, release)()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, testEnv) }()
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatalf("the %s was not started", name)
	}
	cancel()
	<-ctxEnded
	select {
	case err := <-done:
		close(release)
		t.Fatalf("run returned (%v) while the %s was still running", err, name)
	case <-time.After(3 * time.Second):
	}
	close(release)
	require.NoError(t, <-done)
}

func TestRun_WaitsForTheOutboxWorker(t *testing.T) {
	waitsFor(t, "outbox worker", func(started, ctxEnded, release chan struct{}) func() {
		old := runOutbox
		runOutbox = func(ctx context.Context, _ *worker.OutboxWorker) {
			close(started)
			<-ctx.Done()
			close(ctxEnded)
			<-release
		}
		return func() { runOutbox = old }
	})
}

func TestRun_WaitsForTheOutboxPruner(t *testing.T) {
	waitsFor(t, "outbox pruner", func(started, ctxEnded, release chan struct{}) func() {
		old := runOutboxPruner
		runOutboxPruner = func(ctx context.Context, _ *outbox.Pruner) {
			close(started)
			<-ctx.Done()
			close(ctxEnded)
			<-release
		}
		return func() { runOutboxPruner = old }
	})
}

// fiberOrder is a completed order with the Fiber 1G bundle and the Wifi 6 router (RFS_CPE).
func fiberOrder(orderID, sagaID, customer string) map[string]any {
	return map[string]any{
		"sagaId": sagaID, "orderId": orderID, "cartId": uuid.NewString(), "customerId": customer,
		"items": []map[string]any{
			{"id": "i1", "offeringId": "PO_FIBER_1G_BUNDLE", "quantity": 1,
				"productConfig": map[string]string{"Speed": "1000", "SLA": "BestEffort", "Place": "Addr_55"}},
			{"id": "i2", "offeringId": "PO_WIFI6_ROUTER", "quantity": 1},
		},
	}
}

// TestRun_DecomposesAFiberOrderEndToEnd drives the real wiring: evt.order.management.completed
// published to ex.domain.order is consumed, decomposed into CFS_HSI, RFS_GPON and RFS_CPE service order
// items, stored, and relayed through the outbox as cmd.service.order.create on ex.domain.service.
// Redeliveries store and publish nothing more. The test also exercises the relay's retention.
func TestRun_DecomposesAFiberOrderEndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "decomposition_e2e")
	orderID, sagaID, customer := uuid.NewString(), uuid.NewString(), "cust-"+uuid.NewString()
	env := func(k string) string {
		switch k {
		case "DB_URL":
			return dbURL
		case "HTTP_PORT":
			return testProbePort
		}
		return testEnv(k)
	}

	// The test owns ex.domain.service and a queue on it, as the Service Ordering consumer will.
	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclare("ex.domain.service", "topic", true, false, false, false, nil))
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(q.Name, domain.TopicServiceOrderCreate, "ex.domain.service", false, nil))
	msgs, err := ch.Consume(q.Name, "", true, true, false, false, nil)
	require.NoError(t, err)

	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, env) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	probePort()

	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	pubCtx := context.WithValue(context.Background(), prabbit.Key(prabbit.HeaderCorrelationID), "corr-decompose")
	publish := func() {
		_ = pub.Publish(pubCtx, "ex.domain.order", prabbit.EvtOrderManagementCompleted, fiberOrder(orderID, sagaID, customer))
	}

	// The queue is provisioned by the consumer asynchronously: an event published before it is
	// bound is dropped, so it is republished until the command appears (the decomposition is
	// idempotent).
	var msg amqp.Delivery
	require.Eventually(t, func() bool {
		publish()
		select {
		case msg = <-msgs:
			return true
		case <-time.After(500 * time.Millisecond):
			return false
		}
	}, 30*time.Second, 100*time.Millisecond, "cmd.service.order.create was not published")

	var cmd struct {
		ExternalID string `json:"externalId"`
		OrderID    string `json:"orderId"`
		SagaID     string `json:"sagaId"`
		CustomerID string `json:"customerId"`
		Items      []struct {
			ID                 string `json:"id"`
			Action             string `json:"action"`
			ProductOrderItemID string `json:"productOrderItemId"`
			Service            struct {
				Spec struct {
					ID   string `json:"id"`
					Type string `json:"@referredType"`
				} `json:"serviceSpecification"`
				Characteristics []struct {
					Name  string `json:"name"`
					Value string `json:"value"`
				} `json:"serviceCharacteristic"`
			} `json:"service"`
			Relationships []struct {
				Type string `json:"relationshipType"`
				Item struct {
					ID string `json:"id"`
				} `json:"orderItem"`
			} `json:"orderItemRelationship"`
		} `json:"serviceOrderItem"`
	}
	require.NoError(t, json.Unmarshal(msg.Body, &cmd))
	assert.Equal(t, orderID, cmd.OrderID)
	assert.Equal(t, orderID, cmd.ExternalID)
	assert.Equal(t, sagaID, cmd.SagaID)
	assert.Equal(t, customer, cmd.CustomerID)
	require.Len(t, cmd.Items, 3, "the Fiber item's CFS and RFS, and the router's RFS_CPE")
	got := map[string]string{}
	for _, it := range cmd.Items {
		got[it.ID] = it.Service.Spec.ID
		assert.Equal(t, "add", it.Action)
	}
	assert.Equal(t, map[string]string{"i1.1": "CFS_HSI", "i1.2": "RFS_GPON", "i2.1": "RFS_CPE"}, got)
	// The matrix of docs/ANALYSIS_BROADBAND.md s.5.2 rides on the CFS item.
	chars := map[string]string{}
	for _, c := range cmd.Items[0].Service.Characteristics {
		chars[c.Name] = c.Value
	}
	assert.Equal(t, map[string]string{"ProfileID": "PROFILE_1G_GOLD", "QoS": "BE", "SiteID": "Addr_55"}, chars)
	assert.Empty(t, cmd.Items[1].Service.Characteristics)
	assert.Equal(t, "CustomerFacingServiceSpecification", cmd.Items[0].Service.Spec.Type)
	assert.Equal(t, "ResourceFacingServiceSpecification", cmd.Items[1].Service.Spec.Type)
	require.Len(t, cmd.Items[0].Relationships, 1)
	assert.Equal(t, "reliesOn", cmd.Items[0].Relationships[0].Type)
	assert.Equal(t, "i1.2", cmd.Items[0].Relationships[0].Item.ID)
	assert.Equal(t, "corr-decompose", fmt.Sprint(msg.Headers[prabbit.HeaderCorrelationID]), "the correlation id is relayed")

	// A redelivery stores and publishes nothing more.
	publish()
	select {
	case extra := <-msgs:
		t.Fatalf("a redelivered event produced a second command: %s", extra.Body)
	case <-time.After(3 * time.Second):
	}
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, _ := db.DB()
	defer func() { _ = sqlDB.Close() }()
	var n int64
	require.NoError(t, db.Table("decompositions").Where("order_id = ?", orderID).Count(&n).Error)
	assert.EqualValues(t, 1, n)
	var unmapped string
	require.NoError(t, db.Table("decompositions").Select("unmapped_items").Where("order_id = ?", orderID).Scan(&unmapped).Error)
	assert.JSONEq(t, `[]`, unmapped, "the router is no longer unmapped")
}

// TestRun_DecomposesATerminationEndToEnd: evt.order.management.termination.requested published to
// ex.domain.order becomes a cmd.service.order.create whose items are deletes naming the service
// items the product was sold with.
func TestRun_DecomposesATerminationEndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "decomposition_termination")
	orderID, sold := uuid.NewString(), uuid.NewString()
	env := func(k string) string {
		switch k {
		case "DB_URL":
			return dbURL
		case "HTTP_PORT":
			return testProbePort
		}
		return testEnv(k)
	}
	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclare("ex.domain.service", "topic", true, false, false, false, nil))
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(q.Name, domain.TopicServiceOrderCreate, "ex.domain.service", false, nil))
	msgs, err := ch.Consume(q.Name, "", true, true, false, false, nil)
	require.NoError(t, err)

	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, env) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	probePort()

	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	publish := func() {
		_ = pub.Publish(context.Background(), "ex.domain.order", prabbit.EvtOrderManagementTerminationRequested, map[string]any{
			"sagaId": uuid.NewString(), "orderId": orderID, "customerId": "cust-1", "terminationDate": "2026-12-28T10:00:00Z",
			"items": []map[string]any{{"id": "1", "action": "delete", "offeringId": "PO_FIBER_1G_BUNDLE",
				"product": map[string]string{"id": uuid.NewString()}, "originalOrderId": sold, "originalItemId": "i1"}},
		})
	}
	var msg amqp.Delivery
	require.Eventually(t, func() bool {
		publish()
		select {
		case msg = <-msgs:
			return true
		case <-time.After(500 * time.Millisecond):
			return false
		}
	}, 30*time.Second, 100*time.Millisecond, "cmd.service.order.create was not published")

	var cmd struct {
		OrderID string `json:"orderId"`
		Items   []struct {
			ID         string `json:"id"`
			Action     string `json:"action"`
			Terminates struct {
				OrderID string `json:"orderId"`
				ItemID  string `json:"itemId"`
			} `json:"terminates"`
		} `json:"serviceOrderItem"`
	}
	require.NoError(t, json.Unmarshal(msg.Body, &cmd))
	assert.Equal(t, orderID, cmd.OrderID)
	require.Len(t, cmd.Items, 2)
	for n, it := range cmd.Items {
		assert.Equal(t, "delete", it.Action)
		assert.Equal(t, fmt.Sprintf("1.%d", n+1), it.ID)
		assert.Equal(t, sold, it.Terminates.OrderID)
		assert.Equal(t, fmt.Sprintf("i1.%d", n+1), it.Terminates.ItemID)
	}
}

// An order that carries items the service cannot decompose is dead-lettered, not retried.
func TestRun_DeadLettersAnUndecomposableOrder(t *testing.T) {
	dbURL := newDatabase(t, "decomposition_dlq")
	env := func(k string) string {
		if k == "DB_URL" {
			return dbURL
		}
		if k == "HTTP_PORT" {
			return testProbePort
		}
		return testEnv(k)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, env) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()

	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	// q.order.decomposition.dlx is declared by the consumer; bind a probe queue to it.
	dlq, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		ch2, err := conn.Channel()
		if err != nil {
			return false
		}
		defer func() { _ = ch2.Close() }()
		return ch2.QueueBind(dlq.Name, "", "q.order.decomposition.dlx", false, nil) == nil
	}, 30*time.Second, 200*time.Millisecond)
	msgs, err := ch.Consume(dlq.Name, "", true, true, false, false, nil)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		_ = pub.Publish(context.Background(), "ex.domain.order", prabbit.EvtOrderManagementCompleted,
			map[string]any{"sagaId": uuid.NewString(), "orderId": "not-a-uuid", "items": []any{}})
		select {
		case <-msgs:
			return true
		case <-time.After(500 * time.Millisecond):
			return false
		}
	}, 30*time.Second, 100*time.Millisecond, "the invalid event was not dead-lettered")
}

// TestRun_HoldsTheCommandUntilAQueueIsBound: until Service Ordering Management binds a queue to
// cmd.service.order.create on ex.domain.service the broker has nowhere to route the command. The
// relay publishes it mandatory, so the outbox row stays PENDING (it is not marked PUBLISHED and
// lost) and the command is delivered once a queue is bound.
func TestRun_HoldsTheCommandUntilAQueueIsBound(t *testing.T) {
	dbURL := newDatabase(t, "decomposition_hold")
	orderID, sagaID, customer := uuid.NewString(), uuid.NewString(), "cust-"+uuid.NewString()
	env := func(k string) string {
		switch k {
		case "DB_URL":
			return dbURL
		case "HTTP_PORT":
			return testProbePort
		}
		return testEnv(k)
	}
	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclare("ex.domain.service", "topic", true, false, false, false, nil))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, env) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()

	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, _ := db.DB()
	defer func() { _ = sqlDB.Close() }()
	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	count := func(status string) int64 {
		var n int64
		// The table does not exist until the service has migrated: count that as none.
		_ = db.Table("outbox_events").Where("topic = ? AND status = ?", domain.TopicServiceOrderCreate, status).Count(&n).Error
		return n
	}

	require.Eventually(t, func() bool {
		_ = pub.Publish(context.Background(), "ex.domain.order", prabbit.EvtOrderManagementCompleted, fiberOrder(orderID, sagaID, customer))
		return count("PENDING") == 1
	}, 30*time.Second, 200*time.Millisecond, "the command was not stored in the outbox")
	// Several relay polls (every 500ms) pass with no queue bound: the row must stay PENDING.
	time.Sleep(3 * time.Second)
	assert.EqualValues(t, 1, count("PENDING"))
	assert.EqualValues(t, 0, count("PUBLISHED"), "the command was dropped by the broker and marked published")

	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(q.Name, domain.TopicServiceOrderCreate, "ex.domain.service", false, nil))
	msgs, err := ch.Consume(q.Name, "", true, true, false, false, nil)
	require.NoError(t, err)
	select {
	case msg := <-msgs:
		assert.Contains(t, string(msg.Body), orderID)
	case <-time.After(30 * time.Second):
		t.Fatal("the held command was not delivered once a queue was bound")
	}
	require.Eventually(t, func() bool { return count("PUBLISHED") == 1 }, 10*time.Second, 100*time.Millisecond)
	assert.EqualValues(t, 0, count("PENDING"))
}

// serviceOrderCommands binds a probe queue to the command on ex.domain.service, as the Service
// Ordering consumer will, and returns its deliveries.
func serviceOrderCommands(t *testing.T) (*amqp.Channel, <-chan amqp.Delivery) {
	t.Helper()
	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	ch, err := conn.Channel()
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclare("ex.domain.service", "topic", true, false, false, false, nil))
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(q.Name, domain.TopicServiceOrderCreate, "ex.domain.service", false, nil))
	msgs, err := ch.Consume(q.Name, "", true, true, false, false, nil)
	require.NoError(t, err)
	return ch, msgs
}

// A rule the catalog changes by event takes effect without a restart: evt.service.specification.updated
// links a new offering to CFS_HSI and an order for it then decomposes like the Fiber 1G bundle.
func TestRun_ACatalogEventChangesTheRules(t *testing.T) {
	dbURL := newDatabase(t, "decomposition_events")
	env := func(k string) string {
		switch k {
		case "DB_URL":
			return dbURL
		case "HTTP_PORT":
			return testProbePort
		}
		return testEnv(k)
	}
	_, msgs := serviceOrderCommands(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, env) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	updated := map[string]any{"serviceSpecification": map[string]any{
		"id": "CFS_HSI", "@type": domain.TypeCFS, "lifecycleStatus": "Active", "lastUpdate": "2026-12-25T09:00:00Z",
		"serviceSpecCharacteristic": []map[string]string{{"name": "ProfileID"}},
		"serviceSpecRelationship":   []map[string]string{{"id": "RFS_GPON", "relationshipType": "dependency"}},
		"productOffering":           []map[string]string{{"id": "PO_FIBER_SERVICE"}, {"id": "PO_NEW_FIBER"}},
	}}
	orderID := uuid.NewString()
	order := map[string]any{"sagaId": uuid.NewString(), "orderId": orderID, "customerId": "c",
		"items": []map[string]any{{"id": "n1", "offeringId": "PO_NEW_FIBER"}}}
	// The event is republished until the catalog consumer is bound (idempotent: same lastUpdate),
	// and the order with it: an order before the update is stored as unmapped, which is then final,
	// so the order is only sent once the rule is known to be in the replica.
	require.Eventually(t, func() bool {
		_ = pub.Publish(context.Background(), "ex.domain.service", "evt.service.specification.updated", updated)
		var n int64
		db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
		if err != nil {
			return false
		}
		sqlDB, _ := db.DB()
		defer func() { _ = sqlDB.Close() }()
		_ = db.Table("catalog_service_specifications").Where("id = 'CFS_HSI' AND offerings ? 'PO_NEW_FIBER'").Count(&n).Error
		return n == 1
	}, 30*time.Second, 200*time.Millisecond, "the specification event was not replicated")

	require.Eventually(t, func() bool {
		_ = pub.Publish(context.Background(), "ex.domain.order", prabbit.EvtOrderManagementCompleted, order)
		select {
		case msg := <-msgs:
			assert.Contains(t, string(msg.Body), `"n1.1"`)
			assert.Contains(t, string(msg.Body), `"RFS_GPON"`)
			return true
		case <-time.After(500 * time.Millisecond):
			return false
		}
	}, 30*time.Second, 100*time.Millisecond, "the order for the newly linked offering was not decomposed")
}

// An unreachable service catalog is retried, never dead-lettered: the orders that arrive before
// the replica could be loaded wait (the consumer retries them), nothing is stored as unmapped, and
// they decompose once the catalog answers.
func TestRun_AnUnreachableCatalogDelaysOrdersInsteadOfLosingThem(t *testing.T) {
	var up atomic.Bool
	catalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !up.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		catalogHandler(w, r)
	}))
	defer catalog.Close()
	old := catalogRetryDelay
	catalogRetryDelay = 200 * time.Millisecond
	defer func() { catalogRetryDelay = old }()

	dbURL := newDatabase(t, "decomposition_unreachable")
	env := func(k string) string {
		switch k {
		case "DB_URL":
			return dbURL
		case "HTTP_PORT":
			return testProbePort
		case "SERVICE_CATALOG_URL":
			return catalog.URL
		}
		return testEnv(k)
	}
	_, msgs := serviceOrderCommands(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, env) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, _ := db.DB()
	defer func() { _ = sqlDB.Close() }()
	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	// An event published before the consumer's queue exists is dropped: wait for the consumer.
	probe, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = probe.Close() }()
	require.Eventually(t, func() bool {
		ch, err := probe.Channel()
		if err != nil {
			return false
		}
		q, err := ch.QueueDeclarePassive("q.order.decomposition", false, true, false, false, nil)
		if err != nil {
			return false // the failed passive declare closed ch
		}
		_ = ch.Close()
		return q.Consumers == 1
	}, 30*time.Second, 100*time.Millisecond, "the order consumer did not start")
	orderID := uuid.NewString()
	require.NoError(t, pub.Publish(context.Background(), "ex.domain.order", prabbit.EvtOrderManagementCompleted,
		fiberOrder(orderID, uuid.NewString(), "c")))

	time.Sleep(2 * time.Second)
	var stored int64
	require.NoError(t, db.Table("decompositions").Where("order_id = ?", orderID).Count(&stored).Error)
	assert.Zero(t, stored, "no decomposition is stored while the replica is not loaded")
	select {
	case msg := <-msgs:
		t.Fatalf("a command was published without a catalog: %s", msg.Body)
	default:
	}

	up.Store(true)
	select {
	case msg := <-msgs:
		assert.Contains(t, string(msg.Body), orderID)
		assert.Contains(t, string(msg.Body), "CFS_HSI")
	case <-time.After(30 * time.Second):
		t.Fatal("the order was not decomposed once the catalog became reachable")
	}
}

func TestResyncCatalog_ResyncsEveryIntervalAndSurvivesAFailedPass(t *testing.T) {
	uc := &fakeLoader{resyncErr: errors.New("catalog unreachable")}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); resyncCatalog(ctx, uc, 5*time.Millisecond) }()

	require.Eventually(t, func() bool { return uc.resyncs.Load() >= 3 }, 10*time.Second, 5*time.Millisecond,
		"a failed pass must not end the loop")
	cancel()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("resyncCatalog kept running after its context ended")
	}
}

func TestRun_RejectsAnInvalidCatalogResyncInterval(t *testing.T) {
	for _, v := range []string{"soon", "0s", "-1m"} {
		err := run(context.Background(), func(k string) string {
			if k == "ORDER_DECOMPOSITION_CATALOG_RESYNC_INTERVAL" {
				return v
			}
			return testEnv(k)
		})
		require.Error(t, err, v)
		assert.Contains(t, err.Error(), "invalid ORDER_DECOMPOSITION_CATALOG_RESYNC_INTERVAL")
	}
}

// A specification update whose event was lost is healed by the periodic resync, and a
// specification deleted from the catalog with its event lost is tombstoned once two consecutive
// listings lack it.
func TestRun_TheResyncHealsALostSpecificationUpdateAndDelete(t *testing.T) {
	var body atomic.Value
	body.Store(seededCatalog)
	var total atomic.Int32
	total.Store(3)
	catalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Total-Count", strconv.Itoa(int(total.Load())))
		_, _ = w.Write([]byte(body.Load().(string)))
	}))
	defer catalog.Close()
	dbURL := newDatabase(t, "decomposition_resync")
	env := func(k string) string {
		switch k {
		case "DB_URL":
			return dbURL
		case "HTTP_PORT":
			return testProbePort
		case "SERVICE_CATALOG_URL":
			return catalog.URL
		case "ORDER_DECOMPOSITION_CATALOG_RESYNC_INTERVAL":
			return "300ms"
		}
		return testEnv(k)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, env) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, _ := db.DB()
	defer func() { _ = sqlDB.Close() }()
	count := func(where string) int64 {
		var n int64
		_ = db.Table("catalog_service_specifications").Where(where).Count(&n).Error
		return n
	}
	require.Eventually(t, func() bool { return count("deleted_at IS NULL") == 3 }, 30*time.Second, 100*time.Millisecond)

	// The catalog changes with no event: CFS_HSI gets a new offering, RFS_CPE is deleted.
	changed := strings.Replace(seededCatalog, `{"id":"PO_FIBER_SERVICE"}`, `{"id":"PO_FIBER_SERVICE"},{"id":"PO_NEW_FIBER"}`, 1)
	changed = strings.Replace(changed, `"lastUpdate":"2026-12-24T09:00:00Z",
  "serviceSpecCharacteristic":[{"name":"ProfileID"}`, `"lastUpdate":"2026-12-25T10:00:00Z",
  "serviceSpecCharacteristic":[{"name":"ProfileID"}`, 1)
	changed = changed[:strings.Index(changed, ` {"id":"RFS_CPE"`)]
	changed = strings.TrimRight(strings.TrimSpace(changed), ",") + "]"
	body.Store(changed)
	total.Store(2)

	require.Eventually(t, func() bool {
		return count("id = 'CFS_HSI' AND offerings ? 'PO_NEW_FIBER'") == 1 && count("id = 'RFS_CPE' AND deleted_at IS NOT NULL") == 1
	}, 30*time.Second, 100*time.Millisecond, "the resync did not heal the replica")
}
