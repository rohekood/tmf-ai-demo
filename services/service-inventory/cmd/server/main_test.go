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

	"tmf/pkg/apiauth/apiauthtest"
	"tmf/pkg/erasure"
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
	// testIssuer is the token issuer the service under test trusts, started by runTests.
	testIssuer *apiauthtest.Issuer
)

// token mints a token of the test issuer: the customer claim and the scopes given.
func token(sub, customer string, scopes ...string) string {
	return testIssuer.Token(apiauthtest.Claims{Sub: sub, Customer: customer, Scopes: scopes})
}

// operatorToken holds the scope the API checks for every customer: the token the helpers send.
func operatorToken() string { return token("test-operator", "", "service:read:any") }

// authGet sends GET url with the operator token.
func authGet(url string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+operatorToken())
	return http.DefaultClient.Do(req)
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

	var stopIssuer func()
	testIssuer, stopIssuer = apiauthtest.Start()
	defer stopIssuer()

	pgContainer, err := postgres.Run(ctx,
		"postgres:15",
		postgres.WithDatabase("service_db"),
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
		if readyErr := awaitBroker(testRabbitURL, brokerReadyTimeout); readyErr != nil {
			log.Printf("RabbitMQ container started but the broker is not ready: %v", readyErr)
			testRabbitURL = ""
		}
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
		return testEnv(k)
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
		return testEnv(k)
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
		return testEnv(k)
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
		return testEnv(k)
	})
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
}

func TestMain_Signal(t *testing.T) {
	_ = os.Setenv("DB_URL", testDBURL)
	_ = os.Setenv("RABBITMQ_URL", testRabbitURL)
	_ = os.Setenv("AUTH_ISSUER_URL", testIssuer.URL)
	_ = os.Setenv("AUTH_AUDIENCE", apiauthtest.Audience)
	_ = os.Setenv("APP_ENV", "test")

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
	case "AUTH_ISSUER_URL":
		return testIssuer.URL
	case "AUTH_AUDIENCE":
		return apiauthtest.Audience
	case "APP_ENV":
		// Not production, so the erasure keys fall back to the public development key.
		return "test"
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
	return strings.Replace(testDBURL, "/service_db?", "/"+name+"?", 1)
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
	require.NoError(t, db.Exec("CREATE TABLE services (id int)").Error)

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
		assert.Contains(t, err.Error(), "failed to create consumer q.service.inventory")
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
		assert.Contains(t, err.Error(), "failed to subscribe q.service.inventory to evt.service.order.state.changed")
	})

	t.Run("create the cancel consumer", func(t *testing.T) {
		calls := 0
		orig := newConsumerFunc
		newConsumerFunc = func(_ *amqp.Connection, _, queue string, _ ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			calls++
			if queue == "q.service.inventory.cancel" {
				return nil, errors.New("channel refused")
			}
			return fakeConsumer{calls: &calls, failOn: new(int)}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), testEnv)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.service.inventory.cancel")
	})

	t.Run("subscribe the cancel consumer", func(t *testing.T) {
		calls, failOn := 0, 2
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return fakeConsumer{calls: &calls, failOn: &failOn}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), testEnv)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to subscribe q.service.inventory.cancel to evt.order.management.cancelled")
	})

	t.Run("create the erasure consumer", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(_ *amqp.Connection, _, queue string, _ ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			if queue == defaultErasureQueue {
				return nil, errors.New("channel refused")
			}
			return fakeConsumer{calls: new(int), failOn: new(int)}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), testEnv)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.service-inventory.customer.erasure")
	})

	t.Run("subscribe the erasure", func(t *testing.T) {
		calls, failOn := 0, 3
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return fakeConsumer{calls: &calls, failOn: &failOn}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), testEnv)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to subscribe q.service-inventory.customer.erasure to evt.customer.deleted")
	})

	t.Run("the erasure queue is configurable", func(t *testing.T) {
		var queues []string
		orig := newConsumerFunc
		newConsumerFunc = func(_ *amqp.Connection, _, queue string, _ ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			queues = append(queues, queue)
			if queue == "q.custom.erasure" {
				return nil, errors.New("channel refused")
			}
			return fakeConsumer{calls: new(int), failOn: new(int)}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), func(k string) string {
			if k == "ERASURE_QUEUE" {
				return "q.custom.erasure"
			}
			return testEnv(k)
		})

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.custom.erasure")
		assert.Contains(t, queues, "q.custom.erasure")
		assert.NotContains(t, queues, defaultErasureQueue)
	})
}

// The service refuses to start without the key of the erasure ledger unless APP_ENV is a
// development one: nothing is connected before that.
func TestRun_RefusesToStartWithoutTheErasureKey(t *testing.T) {
	for _, appEnv := range []string{"", "staging", "qa"} {
		t.Run("APP_ENV="+appEnv, func(t *testing.T) {
			err := run(context.Background(), func(k string) string {
				if k == "APP_ENV" {
					return appEnv
				}
				return testEnv(k)
			})
			require.Error(t, err)
			assert.ErrorIs(t, err, erasure.ErrKeysMissing)
		})
	}
}

func TestRun_StartsWithTheErasureKeyOutsideDevelopment(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(500 * time.Millisecond); cancel() }()
	require.NoError(t, run(ctx, func(k string) string {
		switch k {
		case "APP_ENV":
			return "staging"
		case "ERASURE_REF_KEY":
			return strings.Repeat("ab", 32)
		}
		return testEnv(k)
	}))
}

func TestRun_PublisherFails(t *testing.T) {
	orig := newPublisher
	newPublisher = func(string) (prabbit.Publisher, error) { return nil, errors.New("no publisher") }
	defer func() { newPublisher = orig }()

	err := run(context.Background(), testEnv)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create publisher")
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

// TestRun_CreatesServicesEndToEnd drives the real wiring: evt.service.order.state.changed
// published to ex.domain.service is consumed, a completed service order's add items become active
// services, and they are served by the TMF638 REST API filtered by customer and state.
// Redeliveries create nothing more, and no other state creates anything.
func TestRun_CreatesServicesEndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "service_e2e")
	serviceOrderID, customer := uuid.NewString(), "cust-"+uuid.NewString()
	env := func(k string) string {
		switch k {
		case "DB_URL":
			return dbURL
		case "HTTP_PORT":
			return testProbePort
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
	pubCtx := context.WithValue(context.Background(), prabbit.Key(prabbit.HeaderCorrelationID), "corr-service")
	publish := func(orderID, state string) {
		_ = pub.Publish(pubCtx, "ex.domain.service", "evt.service.order.state.changed", map[string]any{
			"serviceOrder": map[string]any{
				"id": orderID, "externalId": "po-1", "orderId": "po-1", "sagaId": "saga-1", "customerId": customer, "state": state,
				"serviceOrderItem": []map[string]any{
					{"id": "1", "action": "add", "state": state, "service": map[string]any{"serviceSpecification": map[string]any{"id": "CFS_HSI"}}},
					{"id": "2", "action": "add", "state": state, "service": map[string]any{"serviceSpecification": map[string]any{"id": "RFS_GPON"}}},
				},
			},
		})
	}
	list := func(query string) []map[string]any {
		resp, err := authGet("http://127.0.0.1:" + port + "/tmf-api/serviceInventory/v4/service?relatedParty.id=" + customer + query)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var out []map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		return out
	}

	// The queue is provisioned by the consumer asynchronously: an event published before it is
	// bound is dropped, so it is republished until the services appear (the creation is
	// idempotent). The states before completion are published first: they must create nothing.
	for _, state := range []string{"acknowledged", "inProgress", "failed", "cancelled"} {
		publish(uuid.NewString(), state)
	}
	require.Eventually(t, func() bool {
		publish(serviceOrderID, "completed")
		return len(list("")) == 2
	}, 30*time.Second, 500*time.Millisecond, "the services of the completed service order were not created")

	// Redeliveries create nothing more.
	publish(serviceOrderID, "completed")
	publish(serviceOrderID, "completed")
	time.Sleep(2 * time.Second)
	services := list("")
	require.Len(t, services, 2, "one service per add item, however often the event is delivered")

	bySpec := map[string]map[string]any{}
	for _, s := range services {
		bySpec[s["serviceSpecification"].(map[string]any)["id"].(string)] = s
	}
	s := bySpec["CFS_HSI"]
	require.NotNil(t, s)
	assert.Equal(t, "active", s["state"])
	assert.Equal(t, "Service", s["@type"])
	assert.Equal(t, []any{map[string]any{"id": customer, "role": "customer"}}, s["relatedParty"])
	assert.Equal(t, []any{map[string]any{"serviceOrderId": serviceOrderID, "itemId": "1", "itemAction": "add"}}, s["serviceOrderItem"])

	assert.Len(t, list("&state=active"), 2)
	assert.Empty(t, list("&state=terminated"), "the state filter applies")

	resp, err := authGet("http://127.0.0.1:" + port + s["href"].(string))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

// TestRun_TerminatesTheServicesOfACancelledProductOrder drives the cancel through the real wiring:
// the services of a completed service order are active; evt.order.management.cancelled for their
// product order terminates them (and only them), a redelivery and the other results change
// nothing, and a service order that completes after the cancel is created terminated.
func TestRun_TerminatesTheServicesOfACancelledProductOrder(t *testing.T) {
	dbURL := newDatabase(t, "service_cancel_e2e")
	customer := "cust-" + uuid.NewString()
	cancelled, other, lateOrder := uuid.NewString(), uuid.NewString(), uuid.NewString()
	env := func(k string) string {
		switch k {
		case "DB_URL":
			return dbURL
		case "HTTP_PORT":
			return testProbePort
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
	pubCtx := context.Background()
	// One service order per product order, published once per call: the id is fixed per order so
	// the republishing that waits for the queue binding stays idempotent.
	soIDs := map[string]string{}
	completeOnce := func(productOrder string) {
		if soIDs[productOrder] == "" {
			soIDs[productOrder] = uuid.NewString()
		}
		_ = pub.Publish(pubCtx, "ex.domain.service", "evt.service.order.state.changed", map[string]any{
			"serviceOrder": map[string]any{
				"id": soIDs[productOrder], "orderId": productOrder, "customerId": customer, "state": "completed",
				"serviceOrderItem": []map[string]any{{"id": "1", "action": "add", "service": map[string]any{"serviceSpecification": map[string]any{"id": "CFS_HSI"}}}},
			},
		})
	}
	cancelEvent := func(orderID, result string) {
		_ = pub.Publish(pubCtx, "ex.domain.order", "evt.order.management.cancelled", map[string]any{
			"sagaId": uuid.NewString(), "orderId": orderID, "customerId": customer, "result": result,
		})
	}
	states := func() map[string]string {
		resp, err := authGet("http://127.0.0.1:" + port + "/tmf-api/serviceInventory/v4/service?relatedParty.id=" + customer)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var out []map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		got := map[string]string{}
		for _, s := range out {
			item := s["serviceOrderItem"].([]any)[0].(map[string]any)
			for po, so := range soIDs {
				if item["serviceOrderId"] == so {
					got[po] = s["state"].(string)
				}
			}
		}
		return got
	}

	require.Eventually(t, func() bool {
		completeOnce(cancelled)
		completeOnce(other)
		return len(states()) == 2
	}, 30*time.Second, 500*time.Millisecond, "the services were not created")
	assert.Equal(t, map[string]string{cancelled: "active", other: "active"}, states())

	// Results that cancel nothing, then the real cancel (republished until the queue is bound).
	cancelEvent(cancelled, "not_found")
	require.Eventually(t, func() bool {
		cancelEvent(cancelled, "cancelled")
		return states()[cancelled] == "terminated"
	}, 30*time.Second, 500*time.Millisecond, "the cancel did not terminate the service")
	cancelEvent(cancelled, "cancelled")
	cancelEvent(cancelled, "already_cancelled")
	cancelEvent(other, "not_found")
	time.Sleep(2 * time.Second)
	assert.Equal(t, map[string]string{cancelled: "terminated", other: "active"}, states(), "only the cancelled order's service is terminated")

	// A cancel that overtakes the completed event: the service is created terminated.
	cancelEvent(lateOrder, "cancelled")
	time.Sleep(time.Second)
	require.Eventually(t, func() bool {
		completeOnce(lateOrder)
		return states()[lateOrder] != ""
	}, 30*time.Second, 500*time.Millisecond)
	assert.Equal(t, "terminated", states()[lateOrder])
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
	require.NoError(t, awaitBroker(url, brokerReadyTimeout), "rabbitmq container started but the broker is not ready")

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
			return testEnv(k)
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
			return consumerCount(conn, "q.service.inventory") == 1
		}, 60*time.Second, 200*time.Millisecond, "the service inventory queue must have a consumer")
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

// TestRun_ErasesTheCustomerEndToEnd drives the real wiring of docs/architecture/PERSONAL_DATA.md
// section 4: the services of a customer exist, evt.customer.deleted is published to customer.events,
// and from the service's own queue the services (still active: the network resource exists) get a
// tombstone owner, the audit copies are redacted, the ledger holds the customer's HMAC and
// evt.privacy.customer.erased is published with that HMAC and no id. A late service order of the
// erased customer brings the id back nowhere; a malformed body is dead-lettered without retries.
func TestRun_ErasesTheCustomerEndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "service_erase")
	serviceOrderID, customer := uuid.NewString(), "cust-"+uuid.NewString()
	env := func(k string) string {
		switch k {
		case "DB_URL":
			return dbURL
		case "HTTP_PORT":
			return testProbePort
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

	// The confirmation exchange and a queue bound to it are provisioned by definitions.json in a
	// deployment; the test provisions them itself.
	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclare(erasure.ConfirmationExchange, "topic", true, false, false, false, nil))
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(q.Name, erasure.ConfirmationRoutingKey, erasure.ConfirmationExchange, false, nil))
	confirmations, err := ch.Consume(q.Name, "", true, true, false, false, nil)
	require.NoError(t, err)

	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	list := func() []map[string]any {
		resp, err := authGet("http://127.0.0.1:" + port + "/tmf-api/serviceInventory/v4/service?relatedParty.id=" + customer)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		var out []map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		return out
	}
	completed := func(order string) {
		_ = pub.Publish(context.Background(), "ex.domain.service", "evt.service.order.state.changed", map[string]any{
			"serviceOrder": map[string]any{
				"id": order, "orderId": "po-" + order, "sagaId": "saga-1", "customerId": customer, "state": "completed",
				"serviceOrderItem": []map[string]any{
					{"id": "1", "action": "add", "service": map[string]any{"serviceSpecification": map[string]any{"id": "CFS_HSI"}}},
					{"id": "2", "action": "add", "service": map[string]any{"serviceSpecification": map[string]any{"id": "RFS_GPON"}}},
				},
			},
		})
	}
	require.Eventually(t, func() bool { completed(serviceOrderID); return len(list()) == 2 }, 30*time.Second, 500*time.Millisecond)

	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()
	count := func(query string, args ...any) int {
		var n int
		require.NoError(t, db.Raw(query, args...).Scan(&n).Error)
		return n
	}
	require.Positive(t, count(`SELECT count(*) FROM audit.logged_actions WHERE new_data->>'customer_id' = ?`, customer), "the audit trail names the customer before the erase")

	// The erase queue is provisioned asynchronously: publish until the first confirmation arrives.
	// A self-service erase carries the customer's own id as X-User-ID; the confirmation must not.
	var first erasure.Confirmation
	var firstHeaders amqp.Table
	asCustomer := context.WithValue(context.WithValue(context.WithValue(context.Background(),
		prabbit.Key(prabbit.HeaderUserID), customer),
		prabbit.ContextKeyUser, customer),
		prabbit.Key(prabbit.HeaderAuthorization), "Bearer "+customer)
	asCustomer = context.WithValue(asCustomer, prabbit.ContextKeyCorrelationID, "corr-"+customer)
	require.Eventually(t, func() bool {
		_ = pub.Publish(asCustomer, "customer.events", "evt.customer.deleted", map[string]string{"id": customer})
		select {
		case m := <-confirmations:
			require.NoError(t, json.Unmarshal(m.Body, &first))
			firstHeaders = m.Headers
			return true
		case <-time.After(time.Second):
			return false
		}
	}, 30*time.Second, 100*time.Millisecond, "no confirmation was published")

	keys, err := erasure.LoadConsumerKeys(func(k string) string { return map[string]string{"APP_ENV": "test"}[k] })
	require.NoError(t, err)
	assert.Equal(t, amqp.Table{prabbit.HeaderCorrelationID: "corr-" + customer}, firstHeaders,
		"the confirmation carries the correlation id and no identity")
	assert.Equal(t, "service-inventory", first.Service)
	assert.Equal(t, erasure.OutcomeErased, first.Outcome)
	assert.Equal(t, keys.CustomerRef(customer), first.CustomerRef)
	assert.EqualValues(t, 2, first.Counts["services"])
	assert.Positive(t, first.Counts["audit.logged_actions"])

	assert.Empty(t, list(), "the erased id owns nothing")
	assert.Zero(t, count(`SELECT count(*) FROM services WHERE customer_id = ?`, customer))
	assert.Equal(t, 2, count(`SELECT count(*) FROM services WHERE customer_id LIKE 'erased-%' AND state = 'active' AND service_order_id = ?`, serviceOrderID),
		"the services are kept, anonymised, and still active")
	assert.Zero(t, count(`SELECT count(*) FROM audit.logged_actions WHERE original_data::text LIKE ? OR new_data::text LIKE ? OR query LIKE ?`, "%"+customer+"%", "%"+customer+"%", "%"+customer+"%"))
	assert.Equal(t, 1, count(`SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, keys.CustomerRef(customer)))
	assert.Zero(t, count(`SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, customer), "the ledger never holds the id")
	body, _ := json.Marshal(first)
	assert.NotContains(t, string(body), customer, "the confirmation never carries the id")

	// A late service order of the erased customer is stored under a tombstone owner: the id does not come back.
	completed(uuid.NewString())
	require.Eventually(t, func() bool {
		return count(`SELECT count(*) FROM services WHERE customer_id LIKE 'erased-%'`) == 4
	}, 30*time.Second, 200*time.Millisecond, "the late order's services were not stored")
	assert.Zero(t, count(`SELECT count(*) FROM services WHERE customer_id = ?`, customer))
	assert.Empty(t, list())

	// The redelivery of the event changes nothing and confirms again, as nothing_found.
	require.Eventually(t, func() bool {
		_ = pub.Publish(context.Background(), "customer.events", "evt.customer.deleted", map[string]string{"id": customer})
		select {
		case m := <-confirmations:
			var c erasure.Confirmation
			require.NoError(t, json.Unmarshal(m.Body, &c))
			return c.Outcome == erasure.OutcomeNothingFound
		case <-time.After(time.Second):
			return false
		}
	}, 30*time.Second, 100*time.Millisecond, "the redelivery was not confirmed")

	// A malformed body is dead-lettered at once, not retried.
	require.NoError(t, pub.Publish(context.Background(), "customer.events", "evt.customer.deleted", map[string]any{"id": 7}))
	require.Eventually(t, func() bool {
		dch, err := conn.Channel()
		require.NoError(t, err)
		defer func() { _ = dch.Close() }()
		dlq, err := dch.QueueDeclarePassive("q.service-inventory.customer.erasure.dlq", true, false, false, false, nil)
		return err == nil && dlq.Messages == 1
	}, 30*time.Second, 200*time.Millisecond, "the malformed body was not dead-lettered")
}
