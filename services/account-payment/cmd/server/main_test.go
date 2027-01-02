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
	"tmf/pkg/porttest"
	prabbit "tmf/pkg/rabbitmq"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	tcrabbitmq "github.com/testcontainers/testcontainers-go/modules/rabbitmq"
	"github.com/testcontainers/testcontainers-go/wait"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// testIssuer is the token issuer the service under test trusts, started by runTests.
var testIssuer *apiauthtest.Issuer

var (
	testDBURL     string
	testRabbitURL string
)

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

// runTests starts the database and runs the tests. The container is terminated by a defer, so one
// that already started is cleaned up even when something later fails.
func runTests(m *testing.M) int {
	if err := os.Chdir("../../"); err != nil {
		log.Printf("Failed to chdir: %v", err)
		return 1
	}

	ctx := context.Background()
	pgContainer, err := postgres.Run(ctx,
		"postgres:15",
		postgres.WithDatabase("account_payment_db"),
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

	rmqContainer, err := tcrabbitmq.Run(ctx,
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

// kernelAssignedPort wraps the bind so the address ":"+testProbePort binds port 0.
func kernelAssignedPort(listen func(string, http.Handler) (*health.Server, error)) func(string, http.Handler) (*health.Server, error) {
	return func(addr string, h http.Handler) (*health.Server, error) {
		return listen(porttest.Rewrite(addr), h)
	}
}

// boundPort makes the next run report the port its server bound; the kernel assigns it at the one
// bind the service performs. The returned func waits for that port.
func boundPort(t *testing.T) func() string {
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
	return func() string { t.Helper(); return bound.Wait(t, "http server") }
}

func testEnv(k string) string {
	switch k {
	case "DB_URL":
		return testDBURL
	case "HTTP_PORT":
		return testProbePort
	case "RABBITMQ_URL":
		return testRabbitURL
	case "APP_ENV":
		return "test" // the public development erasure keys
	case "AUTH_ISSUER_URL":
		return testIssuer.URL
	case "AUTH_AUDIENCE":
		return apiauthtest.Audience
	}
	return ""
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
	return strings.Replace(testDBURL, "/account_payment_db?", "/"+name+"?", 1)
}

func envWith(overrides map[string]string) func(string) string {
	return func(k string) string {
		if v, ok := overrides[k]; ok {
			return v
		}
		return testEnv(k)
	}
}

func TestRun_RequiresDBURL(t *testing.T) {
	err := run(context.Background(), func(string) string { return "" })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "DB_URL")
}

func TestRun_RejectsAnInvalidHTTPPortBeforeConnecting(t *testing.T) {
	err := run(context.Background(), envWith(map[string]string{"DB_URL": "postgres://unreachable.invalid/db", "HTTP_PORT": "0"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid HTTP_PORT")
}

func TestRun_BadDBURL(t *testing.T) {
	err := run(context.Background(), envWith(map[string]string{"DB_URL": "postgres://invalid:invalid@localhost:1/invalid?sslmode=disable"}))
	require.Error(t, err)
}

func TestRun_FailsWhenThePortIsTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)

	err = run(context.Background(), envWith(map[string]string{"HTTP_PORT": port}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to start http server")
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
	require.NoError(t, db.Exec("CREATE TABLE billing_accounts (id int)").Error)

	err = run(context.Background(), envWith(map[string]string{"DB_URL": url}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to run migrations")
}

func TestRun_RabbitDialFails(t *testing.T) {
	orig := dialRabbit
	dialRabbit = func(string) (*amqp.Connection, error) { return nil, errors.New("broker down") }
	defer func() { dialRabbit = orig }()

	err := run(context.Background(), envWith(map[string]string{"DB_URL": newDatabase(t, "nobroker")}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to RabbitMQ")
}

// fakeConsumer fails Subscribe.
type fakeConsumer struct{}

func (fakeConsumer) Subscribe(string, prabbit.ConsumerHandler) error {
	return errors.New("bind refused")
}
func (fakeConsumer) Close() error { return nil }

func TestRun_ConsumerFailures(t *testing.T) {
	t.Run("create consumer", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return nil, errors.New("channel refused")
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), envWith(map[string]string{"DB_URL": newDatabase(t, "noconsumer")}))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.account.payment")
	})

	t.Run("subscribe", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return fakeConsumer{}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), envWith(map[string]string{"DB_URL": newDatabase(t, "nosubscribe")}))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to subscribe q.account.payment to evt.customer.created")
	})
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

func TestMain_StopsOnSignal(t *testing.T) {
	t.Setenv("DB_URL", newDatabase(t, "signal"))
	t.Setenv("RABBITMQ_URL", testRabbitURL)
	t.Setenv("APP_ENV", "test")
	t.Setenv("AUTH_ISSUER_URL", testIssuer.URL)
	t.Setenv("AUTH_AUDIENCE", apiauthtest.Audience)
	go func() {
		time.Sleep(500 * time.Millisecond)
		if p, err := os.FindProcess(os.Getpid()); err == nil {
			_ = p.Signal(os.Interrupt)
		}
	}()
	main()
}

// call sends one request to the running service and decodes a JSON object answer.
func call(t *testing.T, method, url, body string, headers ...string) (int, http.Header, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, url, bytes.NewBufferString(body))
	require.NoError(t, err)
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	var out map[string]any
	_ = json.Unmarshal(raw, &out) // a list answer is not an object: callers that need it read it separately
	return resp.StatusCode, resp.Header, out
}

// TestRun_AccountAndPaymentEndToEnd drives the real wiring over HTTP: probes, a billing account
// created and read per customer, a payment captured against the mock gateway, and the idempotency
// key's three outcomes (same request, another request, a decline stored like any result).
func TestRun_AccountAndPaymentEndToEnd(t *testing.T) {
	port := boundPort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "e2e")})) }()
	base := "http://127.0.0.1:" + port()

	require.Eventually(t, func() bool {
		resp, err := http.Get(base + "/readyz")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 60*time.Second, 10*time.Millisecond)
	code, _, _ := call(t, http.MethodGet, base+"/healthz", "")
	assert.Equal(t, http.StatusOK, code)

	const accounts = "/tmf-api/accountManagement/v4/billingAccount"
	const payments = "/tmf-api/paymentManagement/v4/payment"
	customer := uuid.NewString()

	code, _, acc := call(t, http.MethodPost, base+accounts, `{"relatedParty":[{"id":"`+customer+`","role":"customer"}]}`)
	require.Equal(t, http.StatusCreated, code)
	id := acc["id"].(string)
	code, _, _ = call(t, http.MethodPost, base+accounts, `{"relatedParty":[{"id":"`+customer+`","role":"customer"}]}`)
	assert.Equal(t, http.StatusConflict, code, "one account per customer")
	code, _, got := call(t, http.MethodGet, base+accounts+"/"+id, "")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, id, got["id"])

	body := func(value, method string) string {
		return `{"amount":{"unit":"EUR","value":` + value + `},"account":{"id":"` + id + `"},"paymentMethod":{"id":"` + method + `"}}`
	}
	code, _, first := call(t, http.MethodPost, base+payments, body("19.99", "pm-1"), "Idempotency-Key", "order-1")
	require.Equal(t, http.StatusCreated, code)
	assert.Equal(t, "done", first["status"])

	code, hdr, again := call(t, http.MethodPost, base+payments, body("19.99", "pm-1"), "Idempotency-Key", "order-1")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "true", hdr.Get("Idempotent-Replayed"))
	assert.Equal(t, first, again)

	code, _, conflict := call(t, http.MethodPost, base+payments, body("20.00", "pm-1"), "Idempotency-Key", "order-1")
	assert.Equal(t, http.StatusUnprocessableEntity, code)
	assert.Equal(t, "idempotencyKeyReused", conflict["code"])

	code, _, declined := call(t, http.MethodPost, base+payments, body("5.00", "pm-declined"), "Idempotency-Key", "order-2")
	require.Equal(t, http.StatusCreated, code)
	assert.Equal(t, "declined", declined["status"])

	code, _, read := call(t, http.MethodGet, base+payments+"/"+first["id"].(string), "")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, first, read)

	cancel()
	require.NoError(t, <-done)
}

// TestRun_CreatesTheBillingAccountFromTheCustomerEvent drives the real wiring: evt.customer.created
// published to customer.events (the body is a customer entity, as Customer Management's outbox sends it)
// is consumed and the customer's billing account is served by the TMF666 API. A redelivery creates
// nothing more, a POST for that customer is 409 accountExists, a customer that a POST created
// first keeps its account when its event arrives, and a malformed event is dead-lettered.
func TestRun_CreatesTheBillingAccountFromTheCustomerEvent(t *testing.T) {
	port := boundPort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "events")})) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	base := "http://127.0.0.1:" + port()
	const accounts = "/tmf-api/accountManagement/v4/billingAccount"

	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	publish := func(body any) {
		_ = pub.Publish(context.Background(), "customer.events", "evt.customer.created", body)
	}
	list := func(customer string) []any {
		resp, err := http.Get(base + accounts + "?relatedParty.id=" + customer)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		var out []any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		return out
	}

	customer := "cust-" + uuid.NewString()
	// The queue is provisioned by the consumer asynchronously: an event published before it is
	// bound is dropped, so it is republished until the account appears (the creation is idempotent).
	require.Eventually(t, func() bool {
		publish(map[string]any{"id": customer, "name": "Ada Lovelace", "status": "ACTIVE", "partyId": "p-1"})
		return len(list(customer)) == 1
	}, 30*time.Second, 500*time.Millisecond, "the customer's billing account was not created")
	for range 3 {
		publish(map[string]any{"id": customer, "name": "Ada Lovelace"}) // redeliveries
	}
	time.Sleep(time.Second)
	got := list(customer)
	require.Len(t, got, 1, "one account per customer, however often the event is delivered")
	acc := got[0].(map[string]any)
	assert.Equal(t, "Billing account of Ada Lovelace", acc["name"])
	assert.Equal(t, "active", acc["state"])

	code, _, conflict := call(t, http.MethodPost, base+accounts, `{"relatedParty":[{"id":"`+customer+`","role":"customer"}]}`)
	assert.Equal(t, http.StatusConflict, code, "the account the event created is not created again")
	assert.Equal(t, "accountExists", conflict["code"])

	// A POST first: the event that follows changes nothing.
	explicit := "cust-" + uuid.NewString()
	code, _, _ = call(t, http.MethodPost, base+accounts, `{"name":"Chosen","relatedParty":[{"id":"`+explicit+`","role":"customer"}]}`)
	require.Equal(t, http.StatusCreated, code)
	publish(map[string]any{"id": explicit, "name": "Someone"})
	// The malformed event dead-letters; the well-formed one behind it is still processed.
	publish("not a customer")
	follower := "cust-" + uuid.NewString()
	require.Eventually(t, func() bool {
		publish(map[string]any{"id": follower})
		return len(list(follower)) == 1
	}, 30*time.Second, 200*time.Millisecond, "an event behind a malformed one is not processed")
	kept := list(explicit)
	require.Len(t, kept, 1)
	assert.Equal(t, "Chosen", kept[0].(map[string]any)["name"])
	assert.Equal(t, "Billing account of customer "+follower, list(follower)[0].(map[string]any)["name"])
	assertDeadLettered(t, "q.account.payment.dlq")
}

// assertDeadLettered waits until the dead-letter queue holds a message; the queue is declared by
// the consumer (RABBITMQ_PASSIVE_DECLARE is not set in tests).
func assertDeadLettered(t *testing.T, queue string) {
	t.Helper()
	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.Eventually(t, func() bool {
		ch, err := conn.Channel() // a failed passive declare closes its channel
		require.NoError(t, err)
		q, err := ch.QueueDeclarePassive(queue, true, false, false, false, nil)
		return err == nil && q.Messages > 0
	}, 20*time.Second, 200*time.Millisecond, "a malformed event was not dead-lettered to %s", queue)
}

// bindPrivacyQueue declares privacy.events (the broker's definitions do in production) and a queue
// bound to the confirmation key, and returns the bodies that arrive on it.
func bindPrivacyQueue(t *testing.T) <-chan []byte {
	t.Helper()
	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	ch, err := conn.Channel()
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclare("privacy.events", "topic", true, false, false, false, nil))
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(q.Name, "evt.privacy.customer.erased", "privacy.events", false, nil))
	msgs, err := ch.Consume(q.Name, "", true, true, false, false, nil)
	require.NoError(t, err)
	out := make(chan []byte, 16)
	go func() {
		for m := range msgs {
			out <- m.Body
		}
	}()
	return out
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

// The production failure: the broker drops the service's connections while it runs. The service
// must keep working afterwards, not just stay up: the consumer is rebuilt on the reconnected
// connection (a customer event creates its account again) and readiness follows the outage. Runs
// against a broker this test owns: close_all_connections drops every client connection on it.
func TestRun_ResumesConsumingAfterBrokerConnectionLoss(t *testing.T) {
	ctx := context.Background()
	rmq, err := tcrabbitmq.Run(ctx, "rabbitmq:3.12-management-alpine")
	require.NoError(t, err)
	t.Cleanup(func() { _ = rmq.Terminate(ctx) })
	url, err := rmq.AmqpURL(ctx)
	require.NoError(t, err)
	require.NoError(t, awaitBroker(url, brokerReadyTimeout), "rabbitmq container started but the broker is not ready")

	oldDelay := rabbitRetryDelay
	// Long enough that the readiness check can observe the reconnect window.
	rabbitRetryDelay = 750 * time.Millisecond
	t.Cleanup(func() { rabbitRetryDelay = oldDelay })
	port := boundPort(t)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(runCtx, envWith(map[string]string{"DB_URL": newDatabase(t, "reconnect"), "RABBITMQ_URL": url}))
	}()
	probe := port()

	pub, err := prabbit.NewPublisher(url)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	accountExists := func(customer string) bool {
		resp, err := http.Get("http://127.0.0.1:" + probe + "/tmf-api/accountManagement/v4/billingAccount?relatedParty.id=" + customer)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		var out []any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		return len(out) == 1
	}
	// consumes: an event published to the broker creates its customer's account.
	consumes := func(customer string) {
		t.Helper()
		require.Eventually(t, func() bool {
			_ = pub.Publish(context.Background(), "customer.events", "evt.customer.created", map[string]any{"id": customer})
			return accountExists(customer)
		}, 60*time.Second, 500*time.Millisecond, "the consumer did not create the account of %s", customer)
	}

	waitProbe(t, probe, "/readyz", http.StatusOK)
	consumes("before-loss")

	code, _, err := rmq.Exec(ctx, []string{"rabbitmqctl", "close_all_connections", "test"})
	require.NoError(t, err)
	require.Equal(t, 0, code)

	// While the supervisor rebuilds the connection the service is not ready but stays alive: a
	// broker outage must not make the orchestrator kill the pod.
	waitProbe(t, probe, "/readyz", http.StatusServiceUnavailable)
	assert.Equal(t, http.StatusOK, probeStatus(probe, "/healthz"))

	waitProbe(t, probe, "/readyz", http.StatusOK)
	// The publisher's own connection was dropped too and redials on the next publish.
	consumes("after-loss")

	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("run did not stop after the context was cancelled")
	}
}

// TestRun_FollowsTheCustomerLifecycle drives the real wiring through the customer's events: a
// derived account name follows evt.customer.updated, a chosen name does not, a status change
// (updated or stateChange) moves the account between active, inactive and closed, and
// evt.customer.deleted anonymises the account, which is kept closed with its payments, and
// confirms the erase. Redelivering a change changes nothing more, and malformed events are
// dead-lettered.
func TestRun_FollowsTheCustomerLifecycle(t *testing.T) {
	port := boundPort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "lifecycle")})) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	base := "http://127.0.0.1:" + port()
	const accounts = "/tmf-api/accountManagement/v4/billingAccount"

	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	publish := func(key string, body any) {
		_ = pub.Publish(context.Background(), "customer.events", key, body)
	}
	account := func(customer string) map[string]any {
		resp, err := http.Get(base + accounts + "?relatedParty.id=" + customer)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		var out []map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		if len(out) != 1 {
			return nil
		}
		return out[0]
	}
	// eventually republishes the event until the account shows want: the queue is bound
	// asynchronously, and every event is idempotent.
	eventually := func(key string, body map[string]any, customer, field, want string) {
		t.Helper()
		require.Eventually(t, func() bool {
			publish(key, body)
			a := account(customer)
			return a != nil && a[field] == want
		}, 30*time.Second, 300*time.Millisecond, "%s of %s never became %q after %s", field, customer, want, key)
	}

	derived := "cust-" + uuid.NewString()
	eventually("evt.customer.created", map[string]any{"id": derived, "name": "Ada Lovelace"}, derived, "name", "Billing account of Ada Lovelace")
	eventually("evt.customer.updated", map[string]any{"id": derived, "name": "Ada King", "status": "Active"}, derived, "name", "Billing account of Ada King")
	eventually("evt.customer.updated", map[string]any{"id": derived, "name": "Ada King", "status": "Suspended"}, derived, "state", "inactive")
	eventually("evt.customer.stateChange", map[string]any{"id": derived, "name": "Ada King", "status": "Active"}, derived, "state", "active")

	// A name a client chose is kept, the state still follows.
	chosen := "cust-" + uuid.NewString()
	code, _, _ := call(t, http.MethodPost, base+accounts, `{"name":"Chosen","relatedParty":[{"id":"`+chosen+`","role":"customer"}]}`)
	require.Equal(t, http.StatusCreated, code)
	eventually("evt.customer.updated", map[string]any{"id": chosen, "name": "Someone", "status": "Closed"}, chosen, "state", "closed")
	assert.Equal(t, "Chosen", account(chosen)["name"])

	// Deletion erases the customer: the account stays, closed and anonymised, with its payments,
	// and the confirmation reaches privacy.events (declared by the broker's definitions in production).
	id := account(derived)["id"].(string)
	code, _, payment := call(t, http.MethodPost, base+"/tmf-api/paymentManagement/v4/payment",
		`{"amount":{"unit":"EUR","value":10},"account":{"id":"`+id+`"},"paymentMethod":{"id":"pm-1"}}`, "Idempotency-Key", "k-"+derived)
	require.Equal(t, http.StatusCreated, code)
	confirmations := bindPrivacyQueue(t)
	require.Eventually(t, func() bool {
		publish("evt.customer.deleted", map[string]any{"id": derived})
		_, _, a := call(t, http.MethodGet, base+accounts+"/"+id, "")
		return a["state"] == "closed" && a["name"] == "Erased billing account"
	}, 30*time.Second, 300*time.Millisecond, "the account was not anonymised after evt.customer.deleted")
	assert.Nil(t, account(derived), "the account no longer names the customer")
	code, _, kept := call(t, http.MethodGet, base+"/tmf-api/paymentManagement/v4/payment/"+payment["id"].(string), "")
	require.Equal(t, http.StatusOK, code, "the payment stays readable")
	assert.Equal(t, "erased", kept["paymentMethod"].(map[string]any)["id"], "without the payment method token")
	select {
	case body := <-confirmations:
		var c struct{ Service, Outcome, CustomerRef string }
		require.NoError(t, json.Unmarshal(body, &c))
		assert.Equal(t, "account-payment", c.Service)
		assert.Equal(t, "erased", c.Outcome)
		assert.NotContains(t, string(body), derived)
	case <-time.After(30 * time.Second):
		t.Fatal("no evt.privacy.customer.erased arrived")
	}

	// Closed is terminal: a capture with a new key is refused, and a late "updated Active" and a late
	// "created" of the erased customer (the queue is in order, so the sentinel's creation proves
	// they were handled) change and create nothing.
	capture := func(key string) (int, http.Header, map[string]any) {
		return call(t, http.MethodPost, base+"/tmf-api/paymentManagement/v4/payment",
			`{"amount":{"unit":"EUR","value":10},"account":{"id":"`+id+`"},"paymentMethod":{"id":"pm-1"}}`, "Idempotency-Key", key)
	}
	code, _, refused := capture("late-" + derived)
	assert.Equal(t, http.StatusUnprocessableEntity, code)
	assert.Equal(t, "accountNotActive", refused["code"])
	publish("evt.customer.updated", map[string]any{"id": derived, "name": "Ada King", "status": "Active"})
	publish("evt.customer.created", map[string]any{"id": derived, "name": "Ada King"})
	sentinel := "cust-" + uuid.NewString()
	eventually("evt.customer.created", map[string]any{"id": sentinel}, sentinel, "state", "active")
	_, _, after := call(t, http.MethodGet, base+accounts+"/"+id, "")
	assert.Equal(t, "closed", after["state"], "a late Active does not reopen an erased account")
	assert.Equal(t, "Erased billing account", after["name"])
	assert.Nil(t, account(derived), "a late created event does not recreate the account")

	// A change for a customer without an account is acknowledged and ignored; a malformed one is
	// dead-lettered and the event behind it is still processed.
	publish("evt.customer.updated", map[string]any{"id": "nobody-" + uuid.NewString(), "name": "X", "status": "Closed"})
	publish("evt.customer.updated", "not a customer")
	publish("evt.customer.deleted", map[string]any{"id": 42})
	other := "cust-" + uuid.NewString()
	eventually("evt.customer.created", map[string]any{"id": other}, other, "state", "active")
	assertDeadLettered(t, "q.account.payment.dlq")
}
