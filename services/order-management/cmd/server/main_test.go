package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tmf/pkg/apiauth/apiauthtest"
	"tmf/pkg/erasure"
	"tmf/pkg/health"
	"tmf/pkg/outbox"
	"tmf/pkg/porttest"
	prabbit "tmf/pkg/rabbitmq"
	"tmf/services/order-management/internal/adapter/worker"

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
	// testIssuer is the token issuer the service under test trusts (AUTH_ISSUER_URL).
	testIssuer *apiauthtest.Issuer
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
		postgres.WithDatabase("order_db"),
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

// operatorToken is a token of the operator scopes (read and cancel any order), the way the BFF's
// service credential reads orders.
func operatorToken() string {
	return testIssuer.Token(apiauthtest.Claims{Sub: "test-operator", Scopes: []string{"order:read:any", "order:cancel:any"}})
}

// restGet reads url from the TMF622 API as the operator.
func restGet(url string) (*http.Response, error) {
	return restCall(http.MethodGet, url, "", operatorToken())
}

// restCall calls the API with token ("" sends none) and a JSON body.
func restCall(method, url, body, token string) (*http.Response, error) {
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return http.DefaultClient.Do(req)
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
		return authEnv(k)
	})

	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
}

func TestRun_RefusesToStartWithoutAuthConfiguration(t *testing.T) {
	for name, drop := range map[string]string{"issuer": "AUTH_ISSUER_URL", "audience": "AUTH_AUDIENCE"} {
		t.Run(name, func(t *testing.T) {
			err := run(context.Background(), func(k string) string {
				switch k {
				case "DB_URL":
					return "postgres://unreachable.invalid/db"
				case drop:
					return ""
				}
				return authEnv(k)
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), drop)
			assert.NotContains(t, err.Error(), "database", "refused before any connection")
		})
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
		return authEnv(k)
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
		return authEnv(k)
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
	}
	return authEnv(k)
}

// authEnv is the configuration every run needs: the test issuer and its audience, and APP_ENV=test.
func authEnv(k string) string {
	switch k {
	case "AUTH_ISSUER_URL":
		return testIssuer.URL
	case "AUTH_AUDIENCE":
		return apiauthtest.Audience
	case "APP_ENV":
		return "test" // the public development erasure key: ERASURE_REF_KEY is unset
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
	return strings.Replace(testDBURL, "/order_db?", "/"+name+"?", 1)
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
	require.NoError(t, db.Exec("CREATE TABLE product_orders (id int)").Error)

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
		assert.Contains(t, err.Error(), "failed to create consumer q.order.management")
	})

	t.Run("create fulfilment consumer", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(_ *amqp.Connection, _, queue string, _ ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			if queue == "q.order.management.fulfilment" {
				return nil, errors.New("channel refused")
			}
			return fakeConsumer{calls: new(int), failOn: new(int)}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), testEnv)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.order.management.fulfilment")
	})

	t.Run("create assurance consumer", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(_ *amqp.Connection, _, queue string, _ ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			if queue == "q.order.management.assurance" {
				return nil, errors.New("channel refused")
			}
			return fakeConsumer{calls: new(int), failOn: new(int)}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), testEnv)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.order.management.assurance")
	})

	t.Run("create work order consumer", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(_ *amqp.Connection, _, queue string, _ ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			if queue == "q.workforce.completed" {
				return nil, errors.New("channel refused")
			}
			return fakeConsumer{calls: new(int), failOn: new(int)}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), testEnv)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.workforce.completed")
	})

	t.Run("create erasure consumer", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(_ *amqp.Connection, _, queue string, _ ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			if queue == "q.order-management.customer.erasure" {
				return nil, errors.New("channel refused")
			}
			return fakeConsumer{calls: new(int), failOn: new(int)}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), testEnv)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.order-management.customer.erasure")
	})

	for i, key := range []string{prabbit.CmdOrderManagementCreate, prabbit.CmdOrderManagementCancel, prabbit.CmdOrderManagementHold, prabbit.CmdOrderManagementReview, prabbit.EvtOrderSagaStatusChanged, "evt.service.order.state.changed", "evt.troubleticket.resolved", "evt.workorder.completed", "evt.customer.deleted"} {
		queue := "q.order.management"
		switch i {
		case 5:
			queue = "q.order.management.fulfilment"
		case 6:
			queue = "q.order.management.assurance"
		case 7:
			queue = "q.workforce.completed"
		case 8:
			queue = "q.order-management.customer.erasure"
		}
		t.Run("subscribe "+key, func(t *testing.T) {
			calls, failOn := 0, i+1
			orig := newConsumerFunc
			newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
				return fakeConsumer{calls: &calls, failOn: &failOn}, nil
			}
			defer func() { newConsumerFunc = orig }()

			err := run(context.Background(), testEnv)

			require.Error(t, err)
			assert.Contains(t, err.Error(), "failed to subscribe "+queue+" to "+key)
		})
	}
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

// TestRun_CreatesAnOrderEndToEnd drives the real wiring: cmd.order.management.create published to
// ex.domain.order is consumed, the order is stored, and the outbox worker relays
// evt.order.management.created {sagaId, orderId} through the broker with the correlation id kept;
// the order is then served by the REST API, and a redelivered command repeats the same reply.
func TestRun_CreatesAnOrderEndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "order_e2e")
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

	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclare("ex.domain.order", "topic", true, false, false, false, nil))
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(q.Name, prabbit.EvtOrderManagementCreated, "ex.domain.order", false, nil))
	replies, err := ch.Consume(q.Name, "", true, true, false, false, nil)
	require.NoError(t, err)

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

	sagaID, cartID := uuid.NewString(), uuid.NewString()
	cmd := map[string]any{"sagaId": sagaID, "cartId": cartID, "customerId": "cust-7",
		"items": []map[string]any{{"offeringId": "off-1", "quantity": 2}}}
	pubCtx := context.WithValue(context.Background(), prabbit.Key(prabbit.HeaderCorrelationID), "corr-order")
	// The queue is provisioned by the consumer asynchronously: a command published before it is
	// bound is dropped, so it is republished until the reply arrives (the create is idempotent).
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	timeout := time.After(30 * time.Second)
	_ = pub.Publish(pubCtx, "ex.domain.order", prabbit.CmdOrderManagementCreate, cmd)
	var orderID string
	for orderID == "" {
		select {
		case <-tick.C:
			_ = pub.Publish(pubCtx, "ex.domain.order", prabbit.CmdOrderManagementCreate, cmd)
		case d := <-replies:
			var evt struct {
				SagaID  string `json:"sagaId"`
				OrderID string `json:"orderId"`
			}
			require.NoError(t, json.Unmarshal(d.Body, &evt))
			assert.Equal(t, sagaID, evt.SagaID, "the command's sagaId is echoed")
			_, err := uuid.Parse(evt.OrderID)
			require.NoError(t, err, "orderId is a UUID")
			assert.Equal(t, "corr-order", d.Headers[prabbit.HeaderCorrelationID])
			orderID = evt.OrderID
		case <-timeout:
			t.Fatal("the service did not answer with evt.order.management.created")
		}
	}

	resp, err := restGet("http://127.0.0.1:" + port + "/tmf-api/productOrderingManagement/v4/productOrder/" + orderID)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var order struct {
		ID         string `json:"id"`
		ExternalID string `json:"externalId"`
		State      string `json:"state"`
		CartID     string `json:"cartId"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&order))
	assert.Equal(t, orderID, order.ID)
	assert.Equal(t, sagaID, order.ExternalID)
	assert.Equal(t, "acknowledged", order.State)
	assert.Equal(t, cartID, order.CartID)

	// The API is authenticated end to end with real tokens of the configured issuer: no token,
	// a forged one, an expired one and one for another audience are 401; a customer reads and
	// cancels only its own order (cust-7); another customer's order looks unknown (404); the
	// operator scope reaches every order. The order is acknowledged, so the owner's cancel is
	// refused (409) only after the ownership check passed.
	orderURL := "http://127.0.0.1:" + port + "/tmf-api/productOrderingManagement/v4/productOrder/" + orderID
	cancelURL := "http://127.0.0.1:" + port + "/tmf-api/productOrderingManagement/v4/cancelProductOrder"
	cancelBody := `{"productOrder":{"id":"` + orderID + `"}}`
	customer := func(id string) string {
		return testIssuer.Token(apiauthtest.Claims{Sub: "auth0|" + id, Customer: id, Scopes: []string{"order:read", "order:cancel"}})
	}
	status := func(method, url, body, token string) int {
		r, err := restCall(method, url, body, token)
		require.NoError(t, err)
		_ = r.Body.Close()
		return r.StatusCode
	}
	for name, token := range map[string]string{
		"none":           "",
		"forged":         testIssuer.Token(apiauthtest.Claims{Sub: "u", Scopes: []string{"order:read:any"}, BadSignature: true}),
		"expired":        testIssuer.Token(apiauthtest.Claims{Sub: "u", Scopes: []string{"order:read:any"}, TTL: -time.Hour}),
		"other audience": testIssuer.Token(apiauthtest.Claims{Sub: "u", Scopes: []string{"order:read:any"}, Audience: "http://other/api"}),
	} {
		assert.Equal(t, http.StatusUnauthorized, status(http.MethodGet, orderURL, "", token), "read with %s token", name)
		assert.Equal(t, http.StatusUnauthorized, status(http.MethodPost, cancelURL, cancelBody, token), "cancel with %s token", name)
	}
	assert.Equal(t, http.StatusOK, status(http.MethodGet, orderURL, "", customer("cust-7")))
	assert.Equal(t, http.StatusNotFound, status(http.MethodGet, orderURL, "", customer("cust-8")))
	assert.Equal(t, http.StatusForbidden, status(http.MethodGet, orderURL, "", testIssuer.Token(apiauthtest.Claims{Sub: "u", Customer: "cust-7"})))
	assert.Equal(t, http.StatusForbidden, status(http.MethodGet, orderURL[:len(orderURL)-len(orderID)-1], "", customer("cust-7")), "a customer cannot list")
	assert.Equal(t, http.StatusNotFound, status(http.MethodPost, cancelURL, cancelBody, customer("cust-8")))
	assert.Equal(t, http.StatusConflict, status(http.MethodPost, cancelURL, cancelBody, customer("cust-7")), "the owner's cancel gets past the ownership check")
	assert.Equal(t, http.StatusConflict, status(http.MethodPost, cancelURL, cancelBody, operatorToken()))
	assert.Equal(t, http.StatusOK, probeStatus(port, "/healthz"), "the probes stay open")

	// Every further reply, including those of the republished commands, names the same order.
	deadline := time.After(2 * time.Second)
	for {
		select {
		case d := <-replies:
			var evt struct {
				OrderID string `json:"orderId"`
			}
			require.NoError(t, json.Unmarshal(d.Body, &evt))
			assert.Equal(t, orderID, evt.OrderID, "one order per saga")
		case <-deadline:
			return
		}
	}
}

// TestRun_WaitsForTheOutboxWorker: run does not return before the outbox worker has stopped,
// so a tick cannot hit the closed pool or publisher. The order is on channels: the stub, once
// its context ends, blocks until the test releases it, and the test releases it only after
// seeing run still not returned for a settle period (a run that does not wait returns within a
// small fraction of it). run returning must then follow the release.
func TestRun_WaitsForTheOutboxWorker(t *testing.T) {
	started := make(chan struct{})
	ctxEnded := make(chan struct{})
	release := make(chan struct{})
	stopped := make(chan struct{})
	old := runOutbox
	runOutbox = func(ctx context.Context, _ *worker.OutboxWorker) {
		close(started)
		<-ctx.Done()
		close(ctxEnded)
		<-release // a tick still in flight when the context ends
		close(stopped)
	}
	defer func() { runOutbox = old }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, testEnv) }()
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
		t.Fatalf("run returned (%v) while the outbox worker was still running", err)
	case <-time.After(3 * time.Second):
	}
	close(release)
	require.NoError(t, <-done)
	select {
	case <-stopped:
	default:
		t.Fatal("run returned before the outbox worker stopped")
	}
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
			return authEnv(k)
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
			return consumerCount(conn, "q.order.management") == 1 && consumerCount(conn, "q.order.management.fulfilment") == 1
		}, 60*time.Second, 200*time.Millisecond, "the order queue must have a consumer")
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

// TestRun_CancelsAnOrderEndToEnd drives cmd.order.management.cancel through the real wiring: the
// order a create made is cancelled (result cancelled, the REST API shows it), a redelivered cancel
// is answered already_cancelled, and a cancel for an unknown order is answered not_found, each as
// evt.order.management.cancelled {sagaId, orderId, customerId, result} with the correlation id kept.
func TestRun_CancelsAnOrderEndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "order_cancel_e2e")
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

	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclare("ex.domain.order", "topic", true, false, false, false, nil))
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	for _, key := range []string{prabbit.EvtOrderManagementCreated, prabbit.EvtOrderManagementCancelled} {
		require.NoError(t, ch.QueueBind(q.Name, key, "ex.domain.order", false, nil))
	}
	replies, err := ch.Consume(q.Name, "", true, true, false, false, nil)
	require.NoError(t, err)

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
	pubCtx := context.WithValue(context.Background(), prabbit.Key(prabbit.HeaderCorrelationID), "corr-cancel")

	// Until the queue is bound a command is dropped: republish the (idempotent) create until answered.
	sagaID := uuid.NewString()
	create := map[string]any{"sagaId": sagaID, "cartId": uuid.NewString(), "items": []map[string]any{{"offeringId": "o"}}}
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	timeout := time.After(30 * time.Second)
	_ = pub.Publish(pubCtx, "ex.domain.order", prabbit.CmdOrderManagementCreate, create)
	var orderID string
	for orderID == "" {
		select {
		case <-tick.C:
			_ = pub.Publish(pubCtx, "ex.domain.order", prabbit.CmdOrderManagementCreate, create)
		case d := <-replies:
			var evt struct {
				OrderID string `json:"orderId"`
			}
			require.NoError(t, json.Unmarshal(d.Body, &evt))
			orderID = evt.OrderID
		case <-timeout:
			t.Fatal("the service did not answer with evt.order.management.created")
		}
	}

	unknownID := uuid.NewString()
	cancelCmd := func(order string) map[string]string {
		return map[string]string{"sagaId": sagaID, "orderId": order, "reason": "SagaTimedOut"}
	}
	// A malformed command is dead-lettered and answers nothing; the three that follow are answered in order.
	require.NoError(t, pub.Publish(pubCtx, "ex.domain.order", prabbit.CmdOrderManagementCancel, map[string]string{"sagaId": "SAGA_1", "orderId": orderID}))
	for _, id := range []string{orderID, orderID, unknownID} {
		require.NoError(t, pub.Publish(pubCtx, "ex.domain.order", prabbit.CmdOrderManagementCancel, cancelCmd(id)))
	}
	want := []struct{ orderID, result string }{{orderID, "cancelled"}, {orderID, "already_cancelled"}, {unknownID, "not_found"}}
	for i := 0; i < len(want); {
		select {
		case d := <-replies:
			if d.RoutingKey != prabbit.EvtOrderManagementCancelled {
				continue // a late answer to a republished create
			}
			var evt struct {
				SagaID  string `json:"sagaId"`
				OrderID string `json:"orderId"`
				Result  string `json:"result"`
			}
			require.NoError(t, json.Unmarshal(d.Body, &evt))
			assert.Equal(t, sagaID, evt.SagaID)
			assert.Equal(t, want[i].orderID, evt.OrderID)
			assert.Equal(t, want[i].result, evt.Result)
			assert.Equal(t, "corr-cancel", d.Headers[prabbit.HeaderCorrelationID])
			i++
		case <-time.After(30 * time.Second):
			t.Fatalf("answer %d (%v) did not arrive", i, want[i])
		}
	}

	resp, err := restGet("http://127.0.0.1:" + port + "/tmf-api/productOrderingManagement/v4/productOrder/" + orderID)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	var order struct {
		State string `json:"state"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&order))
	assert.Equal(t, "cancelled", order.State)
}

// TestRun_CompletesAnOrderOnTheSagasCompletedStatus drives the completion through the real wiring:
// an order a create made is completed by evt.order.saga.status.changed COMPLETED {orderId} (any
// other status is ignored), which relays evt.order.management.completed carrying the customer and
// the items with the correlation id kept, once however often the status is redelivered; the REST
// API then shows the order completed. A COMPLETED status for an unknown order is dead-lettered.
func TestRun_CompletesAnOrderOnTheSagasCompletedStatus(t *testing.T) {
	dbURL := newDatabase(t, "order_complete_e2e")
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

	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclare("ex.domain.order", "topic", true, false, false, false, nil))
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	for _, key := range []string{prabbit.EvtOrderManagementCreated, prabbit.EvtOrderManagementCompleted} {
		require.NoError(t, ch.QueueBind(q.Name, key, "ex.domain.order", false, nil))
	}
	replies, err := ch.Consume(q.Name, "", true, true, false, false, nil)
	require.NoError(t, err)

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
	pubCtx := context.WithValue(context.Background(), prabbit.Key(prabbit.HeaderCorrelationID), "corr-complete")

	sagaID, cartID := uuid.NewString(), uuid.NewString()
	items := []map[string]any{{"id": "i1", "offeringId": "o1", "quantity": 2}}
	create := map[string]any{"sagaId": sagaID, "cartId": cartID, "customerId": "cust-1", "items": items}
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	timeout := time.After(30 * time.Second)
	_ = pub.Publish(pubCtx, "ex.domain.order", prabbit.CmdOrderManagementCreate, create)
	var orderID string
	for orderID == "" {
		select {
		case <-tick.C:
			_ = pub.Publish(pubCtx, "ex.domain.order", prabbit.CmdOrderManagementCreate, create)
		case d := <-replies:
			var evt struct {
				OrderID string `json:"orderId"`
			}
			require.NoError(t, json.Unmarshal(d.Body, &evt))
			orderID = evt.OrderID
		case <-timeout:
			t.Fatal("the service did not answer with evt.order.management.created")
		}
	}

	status := func(st, order string) map[string]string {
		return map[string]string{"sagaId": sagaID, "cartId": cartID, "status": st, "currentStep": "ORDER_CREATION", "orderId": order}
	}
	// An unknown order's COMPLETED status is dead-lettered and answers nothing; neither does a
	// status other than COMPLETED. The real one, delivered twice, is answered once.
	for _, m := range []map[string]string{status("COMPLETED", uuid.NewString()), status("IN_PROGRESS", orderID), status("COMPLETED", orderID), status("COMPLETED", orderID)} {
		require.NoError(t, pub.Publish(pubCtx, "ex.domain.order", prabbit.EvtOrderSagaStatusChanged, m))
	}
	completed := 0
	deadline := time.After(10 * time.Second)
wait:
	for {
		select {
		case d := <-replies:
			if d.RoutingKey != prabbit.EvtOrderManagementCompleted {
				continue // a late answer to a republished create
			}
			completed++
			var evt struct {
				SagaID     string           `json:"sagaId"`
				OrderID    string           `json:"orderId"`
				CartID     string           `json:"cartId"`
				CustomerID string           `json:"customerId"`
				Items      []map[string]any `json:"items"`
			}
			require.NoError(t, json.Unmarshal(d.Body, &evt))
			assert.Equal(t, sagaID, evt.SagaID)
			assert.Equal(t, orderID, evt.OrderID)
			assert.Equal(t, cartID, evt.CartID)
			assert.Equal(t, "cust-1", evt.CustomerID)
			assert.Len(t, evt.Items, 1)
			assert.Equal(t, "i1", evt.Items[0]["id"])
			assert.Equal(t, "corr-complete", d.Headers[prabbit.HeaderCorrelationID])
		case <-deadline:
			break wait
		}
	}
	assert.Equal(t, 1, completed, "one completed event however often the status is delivered")

	resp, err := restGet("http://127.0.0.1:" + port + "/tmf-api/productOrderingManagement/v4/productOrder/" + orderID)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	var order struct {
		State string `json:"state"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&order))
	assert.Equal(t, "completed", order.State)
}

func TestRun_RejectsAnInvalidOutboxRetention(t *testing.T) {
	for _, v := range []string{"soon", "0s", "-1h"} {
		err := run(context.Background(), func(k string) string {
			if k == "ORDER_MANAGEMENT_OUTBOX_RETENTION" {
				return v
			}
			return testEnv(k)
		})
		require.Error(t, err, v)
		assert.Contains(t, err.Error(), "invalid ORDER_MANAGEMENT_OUTBOX_RETENTION")
	}
}

// TestRun_WaitsForTheOutboxPruner: like the relay, the pruner is waited for before run returns.
func TestRun_WaitsForTheOutboxPruner(t *testing.T) {
	started, ctxEnded, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	old := runOutboxPruner
	runOutboxPruner = func(ctx context.Context, _ *outbox.Pruner) {
		close(started)
		<-ctx.Done()
		close(ctxEnded)
		<-release
	}
	defer func() { runOutboxPruner = old }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, testEnv) }()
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
		t.Fatalf("run returned (%v) while the outbox pruner was still running", err)
	case <-time.After(3 * time.Second):
	}
	close(release)
	require.NoError(t, <-done)
}

// The outbox pruner is wired with the configured retention and interval: the reply of a created
// order is relayed (PUBLISHED) and, once older than the retention, deleted; the order stays.
func TestRun_PrunesPublishedOutboxRows(t *testing.T) {
	oldInterval := outboxPruneInterval
	outboxPruneInterval = 100 * time.Millisecond
	defer func() { outboxPruneInterval = oldInterval }()
	probePort := boundProbePort(t)
	dbURL := newDatabase(t, "order_outbox_prune")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, func(k string) string {
			switch k {
			case "DB_URL":
				return dbURL
			case "HTTP_PORT":
				return testProbePort
			case "ORDER_MANAGEMENT_OUTBOX_RETENTION":
				return "3s"
			}
			return testEnv(k)
		})
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	waitProbe(t, probePort(), "/healthz", http.StatusOK)

	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	require.NoError(t, pub.Publish(context.Background(), "ex.domain.order", prabbit.CmdOrderManagementCreate, map[string]any{
		"sagaId": uuid.NewString(), "cartId": uuid.NewString(), "customerId": "cust-7",
		"items": []map[string]any{{"offeringId": "off-1", "quantity": 1}},
	}))

	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, _ := db.DB()
	defer func() { _ = sqlDB.Close() }()
	count := func(table, where string) int64 {
		var n int64
		require.NoError(t, db.Table(table).Where(where).Count(&n).Error)
		return n
	}
	require.Eventually(t, func() bool { return count("outbox_events", "status = 'PUBLISHED'") == 1 }, 30*time.Second, 100*time.Millisecond, "the reply was never relayed")
	require.Eventually(t, func() bool { return count("outbox_events", "true") == 0 }, 30*time.Second, 200*time.Millisecond, "the published row was never pruned")
	assert.EqualValues(t, 1, count("product_orders", "true"), "pruning the outbox leaves the order")
}

// TestRun_HoldsAndReviewsAnOrderEndToEnd drives the credit referral through the real wiring: a hold
// stores the order held and is answered evt.order.management.held {sagaId, orderId, customerId, reasons} (the REST
// API shows it held, with the reasons as a note); the operator's approval resumes it (inProgress), is
// answered applied, and a repeat is answered already_applied while the opposite decision is a conflict;
// a malformed review or one for an unknown order is dead-lettered without an answer.
func TestRun_HoldsAndReviewsAnOrderEndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "order_review_e2e")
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

	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclare("ex.domain.order", "topic", true, false, false, false, nil))
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	for _, key := range []string{prabbit.EvtOrderManagementHeld, prabbit.EvtOrderManagementReviewed} {
		require.NoError(t, ch.QueueBind(q.Name, key, "ex.domain.order", false, nil))
	}
	replies, err := ch.Consume(q.Name, "", true, true, false, false, nil)
	require.NoError(t, err)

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
	pubCtx := context.WithValue(context.Background(), prabbit.Key(prabbit.HeaderCorrelationID), "corr-review")

	sagaID := uuid.NewString()
	hold := map[string]any{
		"sagaId": sagaID, "cartId": uuid.NewString(), "customerId": "cust-1",
		"items":          []map[string]any{{"offeringId": "o"}},
		"creditReferral": map[string]any{"reasons": []string{"ARREARS"}},
	}
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	timeout := time.After(30 * time.Second)
	_ = pub.Publish(pubCtx, "ex.domain.order", prabbit.CmdOrderManagementHold, hold)
	var orderID string
	for orderID == "" {
		select {
		case <-tick.C:
			_ = pub.Publish(pubCtx, "ex.domain.order", prabbit.CmdOrderManagementHold, hold)
		case d := <-replies:
			var evt struct {
				SagaID  string   `json:"sagaId"`
				OrderID string   `json:"orderId"`
				Reasons []string `json:"reasons"`
			}
			require.NoError(t, json.Unmarshal(d.Body, &evt))
			assert.Equal(t, prabbit.EvtOrderManagementHeld, d.RoutingKey)
			assert.Equal(t, sagaID, evt.SagaID)
			assert.Equal(t, []string{"ARREARS"}, evt.Reasons)
			assert.Equal(t, "corr-review", d.Headers[prabbit.HeaderCorrelationID])
			orderID = evt.OrderID
		case <-timeout:
			t.Fatal("the service did not answer with evt.order.management.held")
		}
	}

	getOrder := func() (state string, body string) {
		resp, err := restGet("http://127.0.0.1:" + port + "/tmf-api/productOrderingManagement/v4/productOrder/" + orderID)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		var o struct {
			State string `json:"state"`
		}
		require.NoError(t, json.Unmarshal(raw, &o))
		return o.State, string(raw)
	}
	state, body := getOrder()
	assert.Equal(t, "held", state)
	assert.Contains(t, body, "Held for credit review: ARREARS")

	review := func(order, decision string) map[string]string {
		return map[string]string{"orderId": order, "decision": decision, "reason": "checked"}
	}
	// Malformed and unknown-order reviews are dead-lettered and answer nothing; the three after are answered in order.
	require.NoError(t, pub.Publish(pubCtx, "ex.domain.order", prabbit.CmdOrderManagementReview, review(orderID, "maybe")))
	require.NoError(t, pub.Publish(pubCtx, "ex.domain.order", prabbit.CmdOrderManagementReview, review(uuid.NewString(), "approved")))
	for _, d := range []string{"approved", "approved", "rejected"} {
		require.NoError(t, pub.Publish(pubCtx, "ex.domain.order", prabbit.CmdOrderManagementReview, review(orderID, d)))
	}
	want := []struct{ decision, result, reason string }{
		{"approved", "applied", "assurance ticket t-3"}, {"approved", "already_applied", "assurance ticket t-3"}, {"rejected", "conflict", "assurance ticket t-4"},
	}
	for i := 0; i < len(want); {
		select {
		case d := <-replies:
			if d.RoutingKey != prabbit.EvtOrderManagementReviewed {
				continue // a late answer to a republished hold
			}
			var evt struct {
				SagaID, OrderID, Decision, Result, Reason string
			}
			require.NoError(t, json.Unmarshal(d.Body, &evt))
			assert.Equal(t, sagaID, evt.SagaID)
			assert.Equal(t, orderID, evt.OrderID)
			assert.Equal(t, want[i].decision, evt.Decision)
			assert.Equal(t, want[i].result, evt.Result)
			assert.Equal(t, "checked", evt.Reason)
			assert.Equal(t, "corr-review", d.Headers[prabbit.HeaderCorrelationID])
			i++
		case <-time.After(30 * time.Second):
			t.Fatalf("answer %d (%v) did not arrive", i, want[i])
		}
	}
	state, body = getOrder()
	assert.Equal(t, "inProgress", state)
	assert.NotContains(t, body, "note", "a released order is no longer held")
}

// TestRun_ResolvedHeldOrderTicketDecidesTheReview drives evt.troubleticket.resolved from Assurance's
// exchange through the real wiring: the credit review ticket of a held order resolved approved
// resumes the order (inProgress) once, as the system and not as the operator named in the event; a
// redelivery is answered already_applied and the opposite decision for it a conflict (both change
// nothing); another ticket source or code changes nothing and answers nothing; an event that can
// never be processed (no ticket id, an order id that is no UUID, an unknown order) is dead-lettered
// and answers nothing, without stopping the consumer.
func TestRun_ResolvedHeldOrderTicketDecidesTheReview(t *testing.T) {
	dbURL := newDatabase(t, "order_ticket_resume_e2e")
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

	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclare("ex.domain.order", "topic", true, false, false, false, nil))
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	for _, key := range []string{prabbit.EvtOrderManagementHeld, prabbit.EvtOrderManagementReviewed} {
		require.NoError(t, ch.QueueBind(q.Name, key, "ex.domain.order", false, nil))
	}
	replies, err := ch.Consume(q.Name, "", true, true, false, false, nil)
	require.NoError(t, err)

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
	pubCtx := context.WithValue(context.Background(), prabbit.Key(prabbit.HeaderCorrelationID), "corr-ticket")
	pubCtx = context.WithValue(pubCtx, prabbit.Key(prabbit.HeaderUserID), "operator-7")

	hold := map[string]any{
		"sagaId": uuid.NewString(), "cartId": uuid.NewString(), "customerId": "cust-1",
		"items":          []map[string]any{{"offeringId": "o"}},
		"creditReferral": map[string]any{"reasons": []string{"ARREARS"}},
	}
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	timeout := time.After(30 * time.Second)
	_ = pub.Publish(pubCtx, "ex.domain.order", prabbit.CmdOrderManagementHold, hold)
	var orderID string
	for orderID == "" {
		select {
		case <-tick.C:
			_ = pub.Publish(pubCtx, "ex.domain.order", prabbit.CmdOrderManagementHold, hold)
		case d := <-replies:
			var evt struct {
				OrderID string `json:"orderId"`
			}
			require.NoError(t, json.Unmarshal(d.Body, &evt))
			orderID = evt.OrderID
		case <-timeout:
			t.Fatal("the service did not answer with evt.order.management.held")
		}
	}

	getState := func() string {
		resp, err := restGet("http://127.0.0.1:" + port + "/tmf-api/productOrderingManagement/v4/productOrder/" + orderID)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		var o struct {
			State string `json:"state"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&o))
		return o.State
	}
	require.Equal(t, "held", getState())

	// The queue is bound by the consumer asynchronously, and an event published before that is
	// dropped by the broker: wait for the consumer, so the sequence below arrives whole and in order.
	require.Eventually(t, func() bool {
		c, err := amqp.Dial(testRabbitURL)
		if err != nil {
			return false
		}
		defer func() { _ = c.Close() }()
		pch, err := c.Channel()
		if err != nil {
			return false
		}
		qs, err := pch.QueueDeclarePassive("q.order.management.assurance", true, false, false, false, nil)
		return err == nil && qs.Consumers == 1
	}, 30*time.Second, 200*time.Millisecond, "the assurance queue must have a consumer")

	ticket := func(id, source, code, order string) map[string]any {
		return map[string]any{"troubleTicket": map[string]any{"id": id, "source": source, "status": "resolved", "resolutionCode": code, "orderId": order}}
	}
	resolved := func(m map[string]any) {
		require.NoError(t, pub.Publish(pubCtx, "ex.domain.assurance", "evt.troubleticket.resolved", m))
	}
	resolved(ticket("t-0", "orderHeld", "approved", ""))                          // no order id: dead-lettered
	resolved(ticket("t-0", "orderHeld", "approved", uuid.NewString()))            // unknown order: dead-lettered
	resolved(ticket("t-1", "serviceOrderFailed", "approved", orderID))            // another ticket: ignored
	resolved(ticket("t-2", "orderHeld", "withdrawn", orderID))                    // another code: the order stays held
	resolved(map[string]any{"troubleTicket": map[string]any{"source": "manual"}}) // no ticket id: dead-lettered
	assert.Equal(t, "held", getState())
	resolved(ticket("t-3", "orderHeld", "approved", orderID))
	resolved(ticket("t-3", "orderHeld", "approved", orderID))
	resolved(ticket("t-4", "orderHeld", "rejected", orderID))
	want := []struct{ decision, result, reason string }{
		{"approved", "applied", "assurance ticket t-3"}, {"approved", "already_applied", "assurance ticket t-3"}, {"rejected", "conflict", "assurance ticket t-4"},
	}
	for i := 0; i < len(want); {
		select {
		case d := <-replies:
			if d.RoutingKey != prabbit.EvtOrderManagementReviewed {
				continue // a late answer to a republished hold
			}
			var evt struct {
				OrderID, Decision, Result, Reason string
			}
			require.NoError(t, json.Unmarshal(d.Body, &evt))
			assert.Equal(t, orderID, evt.OrderID)
			assert.Equal(t, want[i].decision, evt.Decision)
			assert.Equal(t, want[i].result, evt.Result, "answer %d", i)
			assert.Equal(t, want[i].reason, evt.Reason, "the ticket id reaches the answer: the auditor's way to the operator on the ticket")
			assert.Equal(t, "corr-ticket", d.Headers[prabbit.HeaderCorrelationID])
			assert.NotContains(t, d.Headers, prabbit.HeaderUserID, "the answer names no operator")
			i++
		case <-time.After(30 * time.Second):
			t.Fatalf("answer %d (%v) did not arrive", i, want[i])
		}
	}
	assert.Equal(t, "inProgress", getState())

	// Nothing else was answered: the ignored and dead-lettered events produced no review.
	select {
	case d := <-replies:
		assert.NotEqual(t, prabbit.EvtOrderManagementReviewed, d.RoutingKey, "an unexpected review answer")
	case <-time.After(time.Second):
	}

	// The audit trail names the system, not the operator whose id the event carried.
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, _ := db.DB()
	defer func() { _ = sqlDB.Close() }()
	var users []string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'product_orders'
		AND action = 'U' AND new_data->>'id' = ? AND new_data->>'state' = 'inProgress'`, orderID).Scan(&users).Error)
	assert.Equal(t, []string{"system.order-management"}, users)
}

// TestRun_RecordsTheServiceOrderStateAsTheOrdersFulfilment drives evt.service.order.state.changed
// from Service Ordering's exchange through the real wiring: the states, delivered out of order and
// more than once, end as the order's fulfilment (the REST read) beside its unchanged state, one
// evt.order.management.fulfilment.changed per recorded state with the correlation id kept, and an
// event for an unknown product order is dead-lettered and answers nothing.
func TestRun_RecordsTheServiceOrderStateAsTheOrdersFulfilment(t *testing.T) {
	dbURL := newDatabase(t, "order_fulfilment_e2e")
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

	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclare("ex.domain.order", "topic", true, false, false, false, nil))
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	for _, key := range []string{prabbit.EvtOrderManagementCreated, "evt.order.management.fulfilment.changed"} {
		require.NoError(t, ch.QueueBind(q.Name, key, "ex.domain.order", false, nil))
	}
	replies, err := ch.Consume(q.Name, "", true, true, false, false, nil)
	require.NoError(t, err)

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
	pubCtx := context.WithValue(context.Background(), prabbit.Key(prabbit.HeaderCorrelationID), "corr-fulfil")

	create := map[string]any{"sagaId": uuid.NewString(), "cartId": uuid.NewString(), "customerId": "cust-1", "items": []map[string]any{}}
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	timeout := time.After(30 * time.Second)
	_ = pub.Publish(pubCtx, "ex.domain.order", prabbit.CmdOrderManagementCreate, create)
	var orderID string
	for orderID == "" {
		select {
		case <-tick.C:
			_ = pub.Publish(pubCtx, "ex.domain.order", prabbit.CmdOrderManagementCreate, create)
		case d := <-replies:
			var evt struct {
				OrderID string `json:"orderId"`
			}
			require.NoError(t, json.Unmarshal(d.Body, &evt))
			orderID = evt.OrderID
		case <-timeout:
			t.Fatal("the service did not answer with evt.order.management.created")
		}
	}

	so := uuid.NewString()
	event := func(order, state, reason string) map[string]any {
		body := map[string]any{"id": so, "externalId": order, "state": state, "orderDate": "2026-12-02T09:00:00Z", "serviceOrderItem": []any{}}
		if state != "acknowledged" {
			body["startDate"] = "2026-12-02T09:05:00Z"
		}
		if reason != "" {
			body["reason"] = reason
		}
		return map[string]any{"serviceOrder": body}
	}
	// The queue is bound by the consumer asynchronously, and an event published before that is
	// dropped by the broker: wait for the consumer, so the sequence below arrives whole and in order.
	require.Eventually(t, func() bool {
		c, err := amqp.Dial(testRabbitURL)
		if err != nil {
			return false
		}
		defer func() { _ = c.Close() }()
		pch, err := c.Channel()
		if err != nil {
			return false
		}
		qs, err := pch.QueueDeclarePassive("q.order.management.fulfilment", true, false, false, false, nil)
		return err == nil && qs.Consumers == 1
	}, 30*time.Second, 200*time.Millisecond, "the fulfilment queue must have a consumer")
	sequence := []map[string]any{
		event(uuid.NewString(), "inProgress", ""), // an unknown product order: dead-lettered
		event(orderID, "inProgress", ""),
		event(orderID, "acknowledged", ""), // late: ignored
		event(orderID, "inProgress", ""),   // redelivered
		event(orderID, "failed", "no capacity"),
	}
	publishAll := func() {
		for _, m := range sequence {
			require.NoError(t, pub.Publish(pubCtx, "ex.domain.service", "evt.service.order.state.changed", m))
		}
	}
	publishAll()

	url := "http://127.0.0.1:" + port + "/tmf-api/productOrderingManagement/v4/productOrder/" + orderID
	var order struct {
		State      string `json:"state"`
		Fulfilment *struct {
			ServiceOrderID string `json:"serviceOrderId"`
			State          string `json:"state"`
			Reason         string `json:"reason"`
			Fallout        bool   `json:"fallout"`
		} `json:"fulfilment"`
	}
	require.Eventually(t, func() bool {
		resp, err := restGet(url)
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		order.Fulfilment = nil
		return json.NewDecoder(resp.Body).Decode(&order) == nil && order.Fulfilment != nil && order.Fulfilment.State == "failed"
	}, 30*time.Second, 200*time.Millisecond, "the failed state must be recorded")
	assert.Equal(t, "acknowledged", order.State, "the order's own state is untouched")
	assert.Equal(t, so, order.Fulfilment.ServiceOrderID)
	assert.Equal(t, "no capacity", order.Fulfilment.Reason)
	assert.True(t, order.Fulfilment.Fallout)

	// One notification per recorded state: inProgress then failed (the late acknowledged and the
	// repeats record nothing), the failed one flagged as fallout.
	var states []string
	deadline := time.After(3 * time.Second)
collect:
	for {
		select {
		case d := <-replies:
			if d.RoutingKey != "evt.order.management.fulfilment.changed" {
				continue
			}
			var evt struct {
				OrderID         string `json:"orderId"`
				FulfilmentState string `json:"fulfilmentState"`
				Fallout         bool   `json:"fallout"`
			}
			require.NoError(t, json.Unmarshal(d.Body, &evt))
			assert.Equal(t, orderID, evt.OrderID, "the unknown product order answers nothing")
			assert.Equal(t, evt.FulfilmentState == "failed", evt.Fallout)
			assert.Equal(t, "corr-fulfil", d.Headers[prabbit.HeaderCorrelationID])
			states = append(states, evt.FulfilmentState)
		case <-deadline:
			break collect
		}
	}
	assert.Equal(t, []string{"inProgress", "failed"}, states)
}

// TestRun_RecordsACompletedWorkOrderAsTheOrdersInstallation drives evt.workorder.completed from the
// workforce exchange through the real wiring: the first completed work order of a product order is
// recorded (the REST read) beside its unchanged state, delivered more than once or with a second
// work order it records nothing more, one evt.order.management.installation.completed is queued with
// the correlation id kept, a visit booked for no product order is ignored and one for an unknown
// product order is dead-lettered and answers nothing.
func TestRun_RecordsACompletedWorkOrderAsTheOrdersInstallation(t *testing.T) {
	dbURL := newDatabase(t, "order_installation_e2e")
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

	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclare("ex.domain.order", "topic", true, false, false, false, nil))
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	for _, key := range []string{prabbit.EvtOrderManagementCreated, "evt.order.management.installation.completed"} {
		require.NoError(t, ch.QueueBind(q.Name, key, "ex.domain.order", false, nil))
	}
	replies, err := ch.Consume(q.Name, "", true, true, false, false, nil)
	require.NoError(t, err)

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
	pubCtx := context.WithValue(context.Background(), prabbit.Key(prabbit.HeaderCorrelationID), "corr-install")

	create := map[string]any{"sagaId": uuid.NewString(), "cartId": uuid.NewString(), "customerId": "cust-1", "items": []map[string]any{}}
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	timeout := time.After(30 * time.Second)
	_ = pub.Publish(pubCtx, "ex.domain.order", prabbit.CmdOrderManagementCreate, create)
	var orderID string
	for orderID == "" {
		select {
		case <-tick.C:
			_ = pub.Publish(pubCtx, "ex.domain.order", prabbit.CmdOrderManagementCreate, create)
		case d := <-replies:
			var evt struct {
				OrderID string `json:"orderId"`
			}
			require.NoError(t, json.Unmarshal(d.Body, &evt))
			orderID = evt.OrderID
		case <-timeout:
			t.Fatal("the service did not answer with evt.order.management.created")
		}
	}

	require.Eventually(t, func() bool {
		c, err := amqp.Dial(testRabbitURL)
		if err != nil {
			return false
		}
		defer func() { _ = c.Close() }()
		pch, err := c.Channel()
		if err != nil {
			return false
		}
		qs, err := pch.QueueDeclarePassive("q.workforce.completed", true, false, false, false, nil)
		return err == nil && qs.Consumers == 1
	}, 30*time.Second, 200*time.Millisecond, "the work order queue must have a consumer")

	first, second := uuid.NewString(), uuid.NewString()
	event := func(wo, order string) map[string]any {
		body := map[string]any{
			"id": wo, "state": "completed", "type": "installation", "appointmentId": uuid.NewString(),
			"technicianId": "TECH-001", "completionDate": "2026-12-03T10:00:00Z",
		}
		if order != "" {
			body["productOrderId"] = order
		}
		return map[string]any{"workOrder": body}
	}
	for _, m := range []map[string]any{
		event(uuid.NewString(), uuid.NewString()), // an unknown product order: dead-lettered
		event(uuid.NewString(), ""),               // booked by hand for no order: ignored
		event(first, orderID),
		event(first, orderID),  // redelivered
		event(second, orderID), // a second visit: the first stands
	} {
		require.NoError(t, pub.Publish(pubCtx, "ex.domain.workforce", "evt.workorder.completed", m))
	}

	url := "http://127.0.0.1:" + port + "/tmf-api/productOrderingManagement/v4/productOrder/" + orderID
	var order struct {
		State        string `json:"state"`
		Installation *struct {
			WorkOrderID string `json:"workOrderId"`
			CompletedAt string `json:"completedAt"`
		} `json:"installation"`
	}
	require.Eventually(t, func() bool {
		resp, err := restGet(url)
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		order.Installation = nil
		return json.NewDecoder(resp.Body).Decode(&order) == nil && order.Installation != nil
	}, 30*time.Second, 200*time.Millisecond, "the visit must be recorded")
	assert.Equal(t, "acknowledged", order.State, "the order's own state is untouched")
	assert.Equal(t, first, order.Installation.WorkOrderID)
	assert.Equal(t, "2026-12-03T10:00:00Z", order.Installation.CompletedAt)

	var notified []string
	deadline := time.After(3 * time.Second)
collect:
	for {
		select {
		case d := <-replies:
			if d.RoutingKey != "evt.order.management.installation.completed" {
				continue
			}
			var evt struct {
				OrderID     string `json:"orderId"`
				WorkOrderID string `json:"workOrderId"`
			}
			require.NoError(t, json.Unmarshal(d.Body, &evt))
			assert.Equal(t, orderID, evt.OrderID, "the unknown product order answers nothing")
			assert.Equal(t, "corr-install", d.Headers[prabbit.HeaderCorrelationID])
			notified = append(notified, evt.WorkOrderID)
		case <-deadline:
			break collect
		}
	}
	assert.Equal(t, []string{first}, notified, "one notification, for the visit that stands")
}

func TestProductDirectory_Configuration(t *testing.T) {
	none, err := productDirectory(func(string) string { return "" })
	require.NoError(t, err)
	assert.Nil(t, none, "no PRODUCT_INVENTORY_URL: no termination")

	for _, drop := range []string{"AUTH_TOKEN_URL", "PRODUCT_INVENTORY_CLIENT_ID"} {
		_, err := productDirectory(func(k string) string {
			if k == drop {
				return ""
			}
			return "x"
		})
		require.Error(t, err, drop)
		assert.Contains(t, err.Error(), drop)
	}

	dir, err := productDirectory(func(string) string { return "http://pi" })
	require.NoError(t, err)
	assert.NotNil(t, dir)
}

// TestRun_EndsAProductEndToEnd drives the termination through the real wiring: a customer token
// POSTs an order with a delete item, the product is read from a (fake) Product Inventory with the
// service credential of the test issuer, the order is stored completed and
// evt.order.management.termination.requested is relayed through the broker; the same product cannot
// be ended twice, another customer's product looks unknown and the order cannot be cancelled.
func TestRun_EndsAProductEndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "order_terminate")
	soldOrder, productID, foreignID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	var scope atomic.Value
	inventory := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scope.Store(r.Header.Get("Authorization") != "")
		customer, id := "cust-7", strings.TrimPrefix(r.URL.Path, "/tmf-api/productInventory/v4/product/")
		switch id {
		case foreignID:
			customer = "cust-8"
		case productID:
		default:
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprintf(w, `{"id":%q,"status":"created","productOffering":{"id":"off-1"},"relatedParty":[{"id":%q,"role":"customer"}],
			"productOrderItem":[{"productOrderId":%q,"orderItemId":"item-1"}]}`, id, customer, soldOrder)
	}))
	defer inventory.Close()
	env := func(k string) string {
		switch k {
		case "DB_URL":
			return dbURL
		case "HTTP_PORT":
			return testProbePort
		case "PRODUCT_INVENTORY_URL":
			return inventory.URL
		case "AUTH_TOKEN_URL":
			return testIssuer.URL + "token"
		case "PRODUCT_INVENTORY_CLIENT_ID":
			return "order-management"
		}
		return testEnv(k)
	}
	probePort := boundProbePort(t)

	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclare("ex.domain.order", "topic", true, false, false, false, nil))
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(q.Name, prabbit.EvtOrderManagementTerminationRequested, "ex.domain.order", false, nil))
	events, err := ch.Consume(q.Name, "", true, true, false, false, nil)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, env) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	port := probePort()
	waitProbe(t, port, "/readyz", http.StatusOK)

	// The order that sold the product: completed, its service order completed.
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, _ := db.DB()
	defer func() { _ = sqlDB.Close() }()
	require.NoError(t, db.Exec(`INSERT INTO product_orders (id, saga_id, cart_id, customer_id, state, cart, created_at, updated_at,
		fulfilment_service_order_id, fulfilment_state, fulfilment_at)
		VALUES (?, gen_random_uuid(), 'c', 'cust-7', 'completed', '{}', now(), now(), gen_random_uuid(), 'completed', now())`, soldOrder).Error)

	url := "http://127.0.0.1:" + port + "/tmf-api/productOrderingManagement/v4/productOrder"
	customer := func(id string) string {
		return testIssuer.Token(apiauthtest.Claims{Sub: "auth0|" + id, Customer: id, Scopes: []string{"order:create", "order:cancel"}})
	}
	body := func(id string) string {
		return `{"productOrderItem":[{"action":"delete","product":{"id":"` + id + `"}}]}`
	}
	call := func(id, token string) (*http.Response, string) {
		resp, err := restCall(http.MethodPost, url, body(id), token)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}

	resp, _ := call(productID, "")
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	resp, _ = call(foreignID, customer("cust-7"))
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, "another customer's product looks unknown")

	resp, out := call(productID, customer("cust-7"))
	require.Equal(t, http.StatusCreated, resp.StatusCode, out)
	var order struct {
		ID, State string
		Items     []struct{ Action string } `json:"productOrderItem"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &order))
	assert.Equal(t, "completed", order.State)
	require.Len(t, order.Items, 1)
	assert.Equal(t, "delete", order.Items[0].Action)
	assert.Equal(t, true, scope.Load(), "Product Inventory was read with the service credential")
	_, asked := testIssuer.Calls()
	assert.Equal(t, "product:read:any", asked)

	select {
	case d := <-events:
		var evt struct {
			OrderID, CustomerID string
			Items               []struct {
				Action          string
				OriginalOrderID string
				Product         struct{ ID string }
			}
		}
		require.NoError(t, json.Unmarshal(d.Body, &evt))
		assert.Equal(t, order.ID, evt.OrderID)
		assert.Equal(t, "cust-7", evt.CustomerID)
		require.Len(t, evt.Items, 1)
		assert.Equal(t, soldOrder, evt.Items[0].OriginalOrderID)
		assert.Equal(t, productID, evt.Items[0].Product.ID)
	case <-time.After(30 * time.Second):
		t.Fatal("evt.order.management.termination.requested was not relayed")
	}

	resp, _ = call(productID, customer("cust-7"))
	assert.Equal(t, http.StatusConflict, resp.StatusCode, "a product is ended once")

	cancelled, err := restCall(http.MethodPost, "http://127.0.0.1:"+port+"/tmf-api/productOrderingManagement/v4/cancelProductOrder",
		`{"productOrder":{"id":"`+order.ID+`"}}`, customer("cust-7"))
	require.NoError(t, err)
	_ = cancelled.Body.Close()
	assert.Equal(t, http.StatusConflict, cancelled.StatusCode, "a termination order cannot be cancelled")
}

func TestRun_RefusesToStartWithAProductInventoryAndNoServiceCredential(t *testing.T) {
	err := run(context.Background(), func(k string) string {
		switch k {
		case "DB_URL":
			return "postgres://unreachable.invalid/db"
		case "PRODUCT_INVENTORY_URL":
			return "http://product-inventory"
		}
		return authEnv(k)
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "AUTH_TOKEN_URL")
	assert.NotContains(t, err.Error(), "database", "refused before any connection")
}

// Without ERASURE_REF_KEY the service does not start (outside APP_ENV dev, development, test, local),
// and it refuses before it touches the database or the broker.
func TestRun_RefusesToStartWithoutTheErasureKey(t *testing.T) {
	for _, appEnv := range []string{"", "staging", "preprod"} {
		t.Run("APP_ENV="+appEnv, func(t *testing.T) {
			err := run(context.Background(), func(k string) string {
				switch k {
				case "DB_URL":
					return "postgres://unreachable.invalid/db"
				case "APP_ENV":
					return appEnv
				}
				return authEnv(k)
			})

			require.ErrorIs(t, err, erasure.ErrKeysMissing)
			assert.Contains(t, err.Error(), "ERASURE_REF_KEY")
		})
	}
}

// TestRun_ErasesACustomerEndToEnd drives the erasure through the real wiring: an order of a customer
// is created, evt.customer.deleted is published to customer.events, and the order is anonymised, the
// audit copy redacted, the reply scrubbed from the outbox and evt.privacy.customer.erased published
// to privacy.events (with the HMAC and never the id), once per delivery. A malformed body is
// dead-lettered without a confirmation.
func TestRun_ErasesACustomerEndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "order_erase_e2e")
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

	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	for _, x := range []string{"ex.domain.order", "customer.events", erasure.ConfirmationExchange} {
		require.NoError(t, ch.ExchangeDeclare(x, "topic", true, false, false, false, nil))
	}
	created, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(created.Name, prabbit.EvtOrderManagementCreated, "ex.domain.order", false, nil))
	createdMsgs, err := ch.Consume(created.Name, "", true, true, false, false, nil)
	require.NoError(t, err)
	confirmations, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(confirmations.Name, erasure.ConfirmationRoutingKey, erasure.ConfirmationExchange, false, nil))
	confirmed, err := ch.Consume(confirmations.Name, "", true, true, false, false, nil)
	require.NoError(t, err)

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

	customer := "cust-" + uuid.NewString()
	sagaID := uuid.NewString()
	cmd := map[string]any{"sagaId": sagaID, "cartId": uuid.NewString(), "customerId": customer, "note": "back door",
		"items": []map[string]any{{"offeringId": "off-1", "quantity": 2, "productConfig": map[string]string{"placeId": "geo-1"}}}}
	pubCtx := context.Background()
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	timeout := time.After(30 * time.Second)
	_ = pub.Publish(pubCtx, "ex.domain.order", prabbit.CmdOrderManagementCreate, cmd)
	var orderID string
	for orderID == "" {
		select {
		case <-tick.C:
			_ = pub.Publish(pubCtx, "ex.domain.order", prabbit.CmdOrderManagementCreate, cmd)
		case d := <-createdMsgs:
			var evt struct {
				OrderID string `json:"orderId"`
			}
			require.NoError(t, json.Unmarshal(d.Body, &evt))
			orderID = evt.OrderID
		case <-timeout:
			t.Fatal("the service did not answer with evt.order.management.created")
		}
	}

	// The queue exists once the service runs: a malformed body first (dead-lettered, no confirmation),
	// then the event, twice (a redelivery).
	require.NoError(t, pub.Publish(pubCtx, "customer.events", "evt.customer.deleted", map[string]any{"id": 7}))
	for range 2 {
		require.NoError(t, pub.Publish(pubCtx, "customer.events", "evt.customer.deleted", map[string]string{"id": customer}))
	}
	ref := mustKeys(t).CustomerRef(customer)
	var outcomes []erasure.Outcome
	for len(outcomes) < 2 {
		select {
		case d := <-confirmed:
			assert.NotContains(t, string(d.Body), customer, "the confirmation never carries the id")
			var c erasure.Confirmation
			require.NoError(t, json.Unmarshal(d.Body, &c))
			assert.Equal(t, ref, c.CustomerRef)
			assert.Equal(t, "order-management", c.Service)
			outcomes = append(outcomes, c.Outcome)
		case <-time.After(30 * time.Second):
			t.Fatalf("confirmations so far: %v", outcomes)
		}
	}
	assert.Equal(t, []erasure.Outcome{erasure.OutcomeErased, erasure.OutcomeNothingFound}, outcomes)

	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()
	var stored struct{ CustomerID, Cart string }
	require.NoError(t, db.Raw(`SELECT customer_id, cart::text AS cart FROM product_orders WHERE id = ?`, orderID).Scan(&stored).Error)
	assert.True(t, erasure.IsTombstoneID(stored.CustomerID), stored.CustomerID)
	assert.NotContains(t, stored.Cart, "back door")
	assert.NotContains(t, stored.Cart, "geo-1")
	assert.Contains(t, stored.Cart, "off-1")
	var leaked int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE original_data::text LIKE ? OR new_data::text LIKE ?`, "%"+customer+"%", "%"+customer+"%").Scan(&leaked).Error)
	assert.Zero(t, leaked)
	require.NoError(t, db.Raw(`SELECT count(*) FROM outbox_events WHERE payload::text LIKE ?`, "%"+customer+"%").Scan(&leaked).Error)
	assert.Zero(t, leaked)
}

func mustKeys(t *testing.T) *erasure.Keys {
	t.Helper()
	keys, err := erasure.LoadConsumerKeys(testEnv)
	require.NoError(t, err)
	return keys
}
