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
	"tmf/services/credit-check/internal/core/domain"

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

// testRefKey is an ERASURE_REF_KEY for the tests that run with a non-development APP_ENV.
const testRefKey = "abababababababababababababababababababababababababababababababab"

var testRabbitURL, testDBURL string

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

// runTests starts the database and the broker and runs the tests; the containers are terminated
// by defers.
func runTests(m *testing.M) int {
	// The migrations are read relative to the service root, as in the container.
	if err := os.Chdir("../../"); err != nil {
		log.Printf("Failed to chdir: %v", err)
		return 1
	}
	ctx := context.Background()
	pgContainer, err := postgres.Run(ctx,
		"postgres:15",
		postgres.WithDatabase("credit_db"),
		postgres.WithUsername("testuser"),
		postgres.WithPassword("testpass"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).WithStartupTimeout(30*time.Second)),
	)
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

// testProbePort is the HTTP_PORT value tests use to ask for a kernel-assigned port (porttest).
const testProbePort = porttest.Sentinel

// kernelAssignedPort wraps the probe-server bind so the address ":"+testProbePort binds port 0.
func kernelAssignedPort(listen func(string, http.Handler) (*health.Server, error)) func(string, http.Handler) (*health.Server, error) {
	return func(addr string, h http.Handler) (*health.Server, error) {
		return listen(porttest.Rewrite(addr), h)
	}
}

// boundProbePort makes the next run report the port its probe server bound.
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

func testEnv(extra map[string]string) func(string) string {
	return func(k string) string {
		if v, ok := extra[k]; ok {
			return v
		}
		switch k {
		case "RABBITMQ_URL":
			return testRabbitURL
		case "DB_URL":
			return testDBURL
		case "HTTP_PORT":
			return testProbePort
		case "AUTH_ISSUER_URL":
			return "http://issuer.invalid/"
		case "AUTH_AUDIENCE":
			return "http://localhost/api"
		case "APP_ENV":
			// Not production, so the erasure keys fall back to the public development key.
			return "test"
		}
		return ""
	}
}

var dbCounter atomic.Int64

// newDatabase creates an empty, uniquely named database on the test Postgres and returns its
// URL; it is dropped on cleanup.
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
	return strings.Replace(testDBURL, "/credit_db?", "/"+name+"?", 1)
}

// seedHistory writes credit_history rows the way the operator does (SQL against the store); the
// service is started first so its migrations have created the table.
func seedHistory(t *testing.T, dbURL string, rows ...string) {
	t.Helper()
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()
	for _, r := range rows {
		require.NoError(t, db.Exec("INSERT INTO credit_history (customer_id, customer_since, defaults_last_24_months, arrears_amount) VALUES "+r).Error)
	}
}

// openTestDB opens the database at dbURL, closed on cleanup.
func openTestDB(t *testing.T, dbURL string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

func TestRun_NoDBURL(t *testing.T) {
	err := run(context.Background(), func(k string) string {
		if k == "RABBITMQ_URL" {
			return "amqp://unreachable.invalid/"
		}
		return ""
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "DB_URL environment variable is required")
}

func TestRun_BadDBURL(t *testing.T) {
	err := run(context.Background(), testEnv(map[string]string{"DB_URL": "postgres://invalid:invalid@localhost:1/invalid?sslmode=disable"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to database")
}

func TestRun_MigrationSourceMissing(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(t.TempDir()))
	defer func() { require.NoError(t, os.Chdir(wd)) }()

	err = run(context.Background(), testEnv(nil))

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
	require.NoError(t, db.Exec("CREATE TABLE credit_history (id int)").Error)

	err = run(context.Background(), testEnv(map[string]string{"DB_URL": url}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to run migrations")
}

func TestRun_RejectsAnInvalidHealthPortBeforeConnecting(t *testing.T) {
	err := run(context.Background(), func(k string) string {
		switch k {
		case "RABBITMQ_URL":
			return "amqp://unreachable.invalid/"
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

func TestRun_FailsWhenThePolicyIsRefused(t *testing.T) {
	old := newPolicy
	t.Cleanup(func() { newPolicy = old })
	newPolicy = func([]string, map[string]domain.Limits) (domain.Policy, error) {
		return domain.Policy{}, errors.New("policy refused")
	}
	err := run(context.Background(), func(k string) string {
		if k == "DB_URL" {
			return "postgres://unreachable.invalid/db"
		}
		return ""
	})
	require.EqualError(t, err, "policy refused")
}

func TestRun_RejectsInvalidCurrencyLimitsBeforeConnecting(t *testing.T) {
	err := run(context.Background(), func(k string) string {
		switch k {
		case "RABBITMQ_URL":
			return "amqp://unreachable.invalid/"
		case "DB_URL":
			return "postgres://unreachable.invalid/db"
		case "CREDIT_CURRENCY_LIMITS":
			return `{"GBP":{"arrearsLargeFrom":0}}`
		}
		return ""
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid CREDIT_CURRENCY_LIMITS")
}

func TestRun_FailsWhenTheHealthPortIsTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)

	err = run(context.Background(), testEnv(map[string]string{"HTTP_PORT": port}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to start health server")
}

func TestRun_RabbitDialFails(t *testing.T) {
	orig := dialRabbit
	dialRabbit = func(string) (*amqp.Connection, error) { return nil, errors.New("broker down") }
	defer func() { dialRabbit = orig }()

	err := run(context.Background(), testEnv(nil))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to RabbitMQ")
}

func TestRun_BadRabbitURL(t *testing.T) {
	err := run(context.Background(), testEnv(map[string]string{"RABBITMQ_URL": "amqp://invalid:invalid@localhost:1/"}))
	require.Error(t, err)
}

func TestRun_PublisherFails(t *testing.T) {
	orig := newPublisher
	newPublisher = func(string) (prabbit.Publisher, error) { return nil, errors.New("no publisher") }
	defer func() { newPublisher = orig }()

	err := run(context.Background(), testEnv(nil))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create publisher")
}

type fakeConsumer struct{ err error }

func (f fakeConsumer) Subscribe(string, prabbit.ConsumerHandler) error { return f.err }
func (fakeConsumer) Close() error                                      { return nil }

func TestRun_ConsumerFailures(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return nil, errors.New("channel refused")
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), testEnv(nil))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.credit.rpc")
	})
	t.Run("subscribe", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return fakeConsumer{err: errors.New("bind refused")}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), testEnv(nil))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to subscribe q.credit.rpc: failed to bind cmd.credit.check.assess")
	})
}

// The customer-event consumer is built second: its failures must fail the start-up too, and the
// first consumer is closed again.
func TestRun_CustomerEventConsumerFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		secondErr error
		subErr    error
		want      string
	}{
		"create":    {secondErr: errors.New("channel refused"), want: "failed to create consumer q.credit.customer"},
		"subscribe": {subErr: errors.New("bind refused"), want: "failed to subscribe q.credit.customer: failed to bind evt.customer.created"},
	} {
		t.Run(name, func(t *testing.T) {
			orig := newConsumerFunc
			n := 0
			newConsumerFunc = func(_ *amqp.Connection, _, queue string, _ ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
				n++
				if queue == "q.credit.rpc" {
					return fakeConsumer{}, nil
				}
				return fakeConsumer{err: tc.subErr}, tc.secondErr
			}
			defer func() { newConsumerFunc = orig }()

			err := run(context.Background(), testEnv(nil))

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Equal(t, 2, n)
		})
	}
}

func TestRun_ServesProbes(t *testing.T) {
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, testEnv(nil)) }()
	port := probePort()

	waitProbe(t, port, "/healthz", http.StatusOK)
	waitProbe(t, port, "/readyz", http.StatusOK)
	cancel()
	require.NoError(t, <-done)
}

// askCreditCheck sends the command through the real broker the way the checkout will and
// returns the decoded answer.
func askCreditCheck(t *testing.T, client *prabbit.RPCClient, payload any) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	raw, err := client.RequestToExchange(ctx, "ex.domain.sales", "cmd.credit.check.assess", payload)
	require.NoError(t, err)
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

// TestRun_AnswersACreditCheckEndToEnd drives the real wiring: the command goes through the
// broker to the service, which reads the customer's history from its own database, and the three
// outcomes, the exemption list from the environment and the error envelope come back through the
// caller's reply queue. Callers send no facts.
// The customer events give a customer its tenure: a customer created long ago (or updated, for
// one that existed before Credit Check had a store) is scored with the tenure bonus, a fresh one
// is not, and an earlier operator-seeded date is never overwritten. The probes count the
// consumers.
func TestRun_LearnsTenureFromCustomerEvents(t *testing.T) {
	dbURL := newDatabase(t, "credit_events")
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, testEnv(map[string]string{"DB_URL": dbURL})) }()
	port := probePort()
	waitProbe(t, port, "/readyz", http.StatusOK)
	waitProbe(t, port, "/healthz", http.StatusOK)
	seedHistory(t, dbURL, "('seeded', now() - interval '60 months', 0, 0)")

	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	require.NoError(t, pub.DeclareTopicExchange(customerEventsExchange, true, false, false, false))
	old := time.Now().AddDate(-3, 0, 0).UTC().Format(time.RFC3339Nano)
	fresh := time.Now().UTC().Format(time.RFC3339Nano)
	late := time.Now().AddDate(-1, 0, 0).UTC().Format(time.RFC3339Nano)
	for key, body := range map[string]map[string]any{
		"evt.customer.created": {"id": "old-1", "validForStart": old, "createdAt": fresh},
		"evt.customer.updated": {"id": "old-2", "createdAt": old},
	} {
		require.NoError(t, pub.Publish(ctx, customerEventsExchange, key, body))
	}
	require.NoError(t, pub.Publish(ctx, customerEventsExchange, "evt.customer.created", map[string]any{"id": "new-1", "validForStart": fresh}))
	require.NoError(t, pub.Publish(ctx, customerEventsExchange, "evt.customer.created", map[string]any{"id": "seeded", "validForStart": late}))
	require.NoError(t, pub.Publish(ctx, customerEventsExchange, "evt.customer.created", map[string]any{"id": "old-1", "validForStart": fresh}))

	client, err := prabbit.NewRPCClient(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	score := func(id string) float64 {
		return askCreditCheck(t, client, map[string]any{"customerId": id, "monthlyAmount": 49.9})["score"].(float64)
	}
	require.Eventually(t, func() bool { return score("old-2") == 610 && score("old-1") == 610 && score("seeded") == 610 }, 30*time.Second, 200*time.Millisecond,
		"customers older than 24 months are scored with the tenure bonus")
	assert.EqualValues(t, 550, score("new-1"), "a fresh customer has no tenure bonus")
	assert.EqualValues(t, 610, score("seeded"), "an earlier seeded date is kept")
	assert.EqualValues(t, 610, score("old-1"), "a later event does not move the date later")

	cancel()
	require.NoError(t, <-done)
}

func TestRun_AnswersACreditCheckEndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "credit_e2e")
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, testEnv(map[string]string{"DB_URL": dbURL, "CREDIT_EXEMPT_CUSTOMER_IDS": "vip-1, vip-2",
			"CREDIT_CURRENCY_LIMITS": `{"GBP":{"arrearsLargeFrom":85,"arrearsHardLimit":430,"highCommitmentFrom":215}}`}))
	}()
	waitProbe(t, probePort(), "/readyz", http.StatusOK)
	seedHistory(t, dbURL,
		"('c-1', now() - interval '30 months', 0, 0)",
		"('c-2', NULL, 0, 100)",
		"('c-3', NULL, 2, 0)",
		"('vip-2', NULL, 9, 0)")

	client, err := prabbit.NewRPCClient(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	approved := askCreditCheck(t, client, map[string]any{"customerId": "c-1", "monthlyAmount": 49.9})
	assert.Equal(t, "approved", approved["decision"])
	assert.EqualValues(t, 610, approved["score"], "tenure comes from the stored customer-since date")

	referred := askCreditCheck(t, client, map[string]any{"customerId": "c-2"})
	assert.Equal(t, "referred", referred["decision"])

	declined := askCreditCheck(t, client, map[string]any{"customerId": "c-3"})
	assert.Equal(t, "declined", declined["decision"])
	assert.Equal(t, []any{"PRIOR_DEFAULTS"}, declined["reasons"])

	// A caller cannot improve a record by sending facts.
	forged := askCreditCheck(t, client, map[string]any{"customerId": "c-3", "defaultsLast24Months": 0, "tenureMonths": 99})
	assert.Equal(t, "declined", forged["decision"])

	// No record is a clean record.
	clean := askCreditCheck(t, client, map[string]any{"customerId": "nobody-knows"})
	assert.Equal(t, "approved", clean["decision"])
	assert.EqualValues(t, 550, clean["score"])

	exempt := askCreditCheck(t, client, map[string]any{"customerId": "vip-2"})
	assert.Equal(t, "approved", exempt["decision"])
	assert.Equal(t, []any{"EXEMPT_CUSTOMER"}, exempt["reasons"])

	// GBP has configured limits: 215 is its high-commitment boundary, 216 is over it.
	gbpAtLimit := askCreditCheck(t, client, map[string]any{"customerId": "c-4", "currency": "GBP", "monthlyAmount": 215})
	assert.Equal(t, "approved", gbpAtLimit["decision"])
	gbpOver := askCreditCheck(t, client, map[string]any{"customerId": "c-4", "currency": "GBP", "monthlyAmount": 216})
	assert.Equal(t, "referred", gbpOver["decision"])
	unconfigured := askCreditCheck(t, client, map[string]any{"customerId": "c-5", "currency": "USD", "monthlyAmount": 10})
	assert.Equal(t, "unsupported_currency", unconfigured["code"])
	assert.NotContains(t, unconfigured, "decision")

	bad := askCreditCheck(t, client, map[string]any{"monthlyAmount": 1})
	assert.Equal(t, "invalid_request", bad["code"])

	// The history is read on every request, not cached: a change shows in the next decision.
	seedHistory(t, dbURL, "('c-6', NULL, 3, 0)")
	changed := askCreditCheck(t, client, map[string]any{"customerId": "c-6"})
	assert.Equal(t, "declined", changed["decision"])

	cancel()
	require.NoError(t, <-done)
}

// A history that cannot be read is no decision: the caller gets the internal envelope (and fails
// closed), never an approval of an unknown record.
func TestRun_AnswersInternalWhenTheHistoryStoreFails(t *testing.T) {
	dbURL := newDatabase(t, "credit_broken")
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, testEnv(map[string]string{"DB_URL": dbURL})) }()
	waitProbe(t, probePort(), "/readyz", http.StatusOK)

	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()
	require.NoError(t, db.Exec("DROP TABLE credit_history").Error)

	client, err := prabbit.NewRPCClient(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	got := askCreditCheck(t, client, map[string]any{"customerId": "c-1"})
	assert.Equal(t, "internal", got["code"])
	assert.NotContains(t, got, "decision")

	cancel()
	require.NoError(t, <-done)
}

func TestMainExecution(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(500 * time.Millisecond)
		cancel()
	}()
	require.NoError(t, run(ctx, testEnv(nil)))
}

func TestRun_DefaultsTheBrokerURL(t *testing.T) {
	var got string
	orig := newPublisher
	newPublisher = func(url string) (prabbit.Publisher, error) { got = url; return nil, errors.New("stop here") }
	defer func() { newPublisher = orig }()

	require.Error(t, run(context.Background(), func(k string) string {
		switch k {
		case "HTTP_PORT":
			return testProbePort
		case "DB_URL":
			return testDBURL
		case "AUTH_ISSUER_URL":
			return "http://issuer.invalid/"
		case "AUTH_AUDIENCE":
			return "http://localhost/api"
		case "APP_ENV":
			return "test"
		}
		return ""
	}))
	assert.Equal(t, "amqp://guest:guest@localhost:5672/", got)
}

// The production failure: the broker drops the service's connections while it runs. The service
// must keep working afterwards, not just stay up: the consumer is rebuilt on the reconnected
// connection and the command is answered again. Runs against a broker this test owns:
// close_all_connections drops every client connection on it.
func TestRun_AnswersAgainAfterBrokerConnectionLoss(t *testing.T) {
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
		done <- run(runCtx, testEnv(map[string]string{"RABBITMQ_URL": url}))
	}()
	port := probePort()
	waitProbe(t, port, "/readyz", http.StatusOK)

	code, _, err := rmq.Exec(ctx, []string{"rabbitmqctl", "close_all_connections", "test"})
	require.NoError(t, err)
	require.Equal(t, 0, code)

	// While the supervisor rebuilds the connection the service is not ready but stays alive: a
	// broker outage must not make the orchestrator kill the pod.
	waitProbe(t, port, "/readyz", http.StatusServiceUnavailable)
	assert.Equal(t, http.StatusOK, probeStatus(port, "/healthz"))
	waitProbe(t, port, "/readyz", http.StatusOK)

	require.Eventually(t, func() bool {
		client, err := prabbit.NewRPCClient(url)
		if err != nil {
			return false
		}
		defer func() { _ = client.Close() }()
		reqCtx, cancelReq := context.WithTimeout(ctx, 3*time.Second)
		defer cancelReq()
		raw, err := client.RequestToExchange(reqCtx, "ex.domain.sales", "cmd.credit.check.assess", map[string]any{"customerId": "c-1"})
		return err == nil && strings.Contains(string(raw), `"approved"`)
	}, 60*time.Second, 200*time.Millisecond, "the command is not answered after the reconnect")

	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("run did not stop after the context was cancelled")
	}
}

func TestMain_Signal(t *testing.T) {
	_ = os.Setenv("RABBITMQ_URL", testRabbitURL)
	_ = os.Setenv("DB_URL", testDBURL)
	_ = os.Setenv("AUTH_ISSUER_URL", "http://issuer.invalid/")
	_ = os.Setenv("AUTH_AUDIENCE", "http://localhost/api")
	_ = os.Setenv("APP_ENV", "test")
	t.Cleanup(func() {
		for _, k := range []string{"RABBITMQ_URL", "DB_URL", "AUTH_ISSUER_URL", "AUTH_AUDIENCE", "APP_ENV"} {
			_ = os.Unsetenv(k)
		}
	})

	go func() {
		time.Sleep(500 * time.Millisecond)
		p, err := os.FindProcess(os.Getpid())
		if err == nil {
			_ = p.Signal(os.Interrupt)
		}
	}()

	main()
}

func TestMain_FatalErrorExitsWithOne(t *testing.T) {
	_ = os.Setenv("HTTP_PORT", "not-a-port")
	t.Cleanup(func() { _ = os.Unsetenv("HTTP_PORT") })
	code := -1
	orig := exit
	exit = func(c int) { code = c }
	defer func() { exit = orig }()

	main()

	assert.Equal(t, 1, code)
}
