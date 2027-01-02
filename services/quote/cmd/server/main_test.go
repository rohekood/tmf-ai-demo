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
		postgres.WithDatabase("quote_db"),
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
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to database")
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
	return strings.Replace(testDBURL, "/quote_db?", "/"+name+"?", 1)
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
	require.NoError(t, db.Exec("CREATE TABLE priced_carts (id int)").Error)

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
		assert.Contains(t, err.Error(), "failed to create consumer q.quote.cart.priced")
	})

	t.Run("create the second consumer", func(t *testing.T) {
		created := 0
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			created++
			if created == 2 {
				return nil, errors.New("channel refused")
			}
			return fakeConsumer{calls: new(int), failOn: new(int)}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), testEnv)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.quote.cart.updated")
	})

	t.Run("create the erasure consumer", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(_ *amqp.Connection, _, queue string, _ ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			if queue == "q.quote.customer.erasure" {
				return nil, errors.New("channel refused")
			}
			return fakeConsumer{calls: new(int), failOn: new(int)}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), testEnv)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.quote.customer.erasure")
	})

	t.Run("subscribe the erasure consumer", func(t *testing.T) {
		calls, failOn := 0, 3
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return fakeConsumer{calls: &calls, failOn: &failOn}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), testEnv)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to subscribe q.quote.customer.erasure to evt.customer.deleted")
	})

	t.Run("subscribe the second consumer", func(t *testing.T) {
		calls, failOn := 0, 2
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return fakeConsumer{calls: &calls, failOn: &failOn}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), testEnv)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to subscribe q.quote.cart.updated to evt.cart.session.updated")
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
		assert.Contains(t, err.Error(), "failed to subscribe q.quote.cart.priced to evt.cart.session.priced")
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

// TestRun_QuotesAPricedCartEndToEnd drives the real wiring: evt.cart.session.priced published to
// ex.domain.commerce is consumed into the replica, a quote is created from it over the TMF648
// REST API, read back, and accepted twice (idempotent); a quote past its validity is cancelled
// and cannot be accepted; a cart that was never priced cannot be quoted.
func TestRun_QuotesAPricedCartEndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "quote_e2e")
	cartID, customer := "cart-"+uuid.NewString(), "cust-"+uuid.NewString()
	env := func(k string) string {
		switch k {
		case "DB_URL":
			return dbURL
		case "HTTP_PORT":
			return testProbePort
		case "QUOTE_VALIDITY":
			return "4s"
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
	origin := "http://127.0.0.1:" + probePort()
	base := origin + "/tmf-api/quoteManagement/v4/quote"

	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	pubCtx := context.Background()
	priced := func(version int, gross float64) {
		_ = pub.Publish(pubCtx, "ex.domain.commerce", prabbit.EvtCartSessionPriced, map[string]any{
			"id": cartID, "customerId": customer, "status": "Active", "version": version,
			"items":            []map[string]any{{"id": "i1", "offeringId": "off-1", "quantity": 2, "unitAmount": 15.99, "currency": "EUR"}},
			"totalPriceAmount": gross, "totalNetAmount": 31.98, "totalTaxAmount": 7.68, "taxRate": 0.24, "totalPriceCurrency": "EUR",
		})
	}
	call := func(method, url, body string) (int, map[string]any) {
		req, err := http.NewRequest(method, url, strings.NewReader(body))
		require.NoError(t, err)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	// evt.quote.accepted is published to ex.domain.sales (provisioned by definitions.json in the
	// real broker): collect it in a queue of the test.
	rch := newChannel(t)
	require.NoError(t, rch.ExchangeDeclare("ex.domain.sales", "topic", true, false, false, false, nil))
	acceptedQ, err := rch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, rch.QueueBind(acceptedQ.Name, prabbit.EvtQuoteAccepted, "ex.domain.sales", false, nil))
	acceptedMsgs, err := rch.Consume(acceptedQ.Name, "", true, true, false, false, nil)
	require.NoError(t, err)

	status, body := call(http.MethodPost, base, `{"cartId":"`+cartID+`"}`)
	require.Equal(t, http.StatusConflict, status, "a cart Pricing has not priced cannot be quoted: %v", body)

	// The queue is provisioned by the consumer asynchronously: an event published before it is
	// bound is dropped, so it is republished until the quote can be created (the upsert is idempotent).
	var quote map[string]any
	require.Eventually(t, func() bool {
		priced(3, 39.66)
		s, b := call(http.MethodPost, base, `{"cartId":"`+cartID+`"}`)
		quote = b
		return s == http.StatusCreated
	}, 30*time.Second, 500*time.Millisecond, "the priced cart never reached the replica")
	assert.Equal(t, "approved", quote["state"])
	assert.Equal(t, "Quote", quote["@type"])
	assert.Equal(t, cartID, quote["cartId"])
	assert.EqualValues(t, 3, quote["cartVersion"], "the cart version the prices are for is exposed")
	assert.Equal(t, []any{map[string]any{"id": customer, "role": "customer"}}, quote["relatedParty"])
	total := quote["quoteTotalPrice"].([]any)[0].(map[string]any)["price"].(map[string]any)
	assert.Equal(t, map[string]any{"unit": "EUR", "value": 39.66}, total["taxIncludedAmount"])
	href := origin + quote["href"].(string)

	status, got := call(http.MethodGet, href, "")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, quote["id"], got["id"])

	status, accepted := call(http.MethodPatch, href, `{"state":"accepted"}`)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "accepted", accepted["state"])
	status, again := call(http.MethodPatch, href, `{"state":"accepted"}`)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, accepted["effectiveQuoteCompletionDate"], again["effectiveQuoteCompletionDate"], "accepting twice keeps the first acceptance")

	// Exactly one evt.quote.accepted, from the first accept (the second one was a no-op).
	select {
	case m := <-acceptedMsgs:
		var evt map[string]any
		require.NoError(t, json.Unmarshal(m.Body, &evt))
		assert.Equal(t, quote["id"], evt["quoteId"])
		assert.Equal(t, cartID, evt["cartId"])
		assert.EqualValues(t, 3, evt["cartVersion"])
		assert.Equal(t, customer, evt["customerId"])
		assert.Equal(t, accepted["effectiveQuoteCompletionDate"], evt["acceptedAt"])
	case <-time.After(30 * time.Second):
		t.Fatal("evt.quote.accepted was never published")
	}
	select {
	case m := <-acceptedMsgs:
		t.Fatalf("a repeated accept published a second event: %s", m.Body)
	case <-time.After(1500 * time.Millisecond):
	}

	// Staleness: the cart changed to version 4 (evt.cart.session.updated) and Pricing has not
	// answered yet, so a quote would take the version 3 prices: refused until the priced event for
	// version 4 arrives.
	require.Eventually(t, func() bool {
		_ = pub.Publish(pubCtx, "ex.domain.commerce", prabbit.EvtCartSessionUpdated, map[string]any{"id": cartID, "version": 4})
		s, b := call(http.MethodPost, base, `{"cartId":"`+cartID+`"}`)
		return s == http.StatusConflict && b["code"] == "cartPricingPending"
	}, 30*time.Second, 300*time.Millisecond, "a quote was possible although the cart is newer than its prices")
	require.Eventually(t, func() bool {
		priced(4, 41)
		s, b := call(http.MethodPost, base, `{"cartId":"`+cartID+`"}`)
		return s == http.StatusCreated && b["cartVersion"] == float64(4)
	}, 30*time.Second, 300*time.Millisecond, "the priced version 4 never made the cart quotable again")

	// Reject and cancel: each is idempotent, final, and 409 invalidTransition from another final state.
	for _, tc := range []struct{ state, other string }{{"rejected", "cancelled"}, {"cancelled", "rejected"}} {
		s, created := call(http.MethodPost, base, `{"cartId":"`+cartID+`"}`)
		require.Equal(t, http.StatusCreated, s)
		h := origin + created["href"].(string)
		s, got := call(http.MethodPatch, h, `{"state":"`+tc.state+`"}`)
		require.Equal(t, http.StatusOK, s, tc.state)
		assert.Equal(t, tc.state, got["state"])
		s, got = call(http.MethodPatch, h, `{"state":"`+tc.state+`"}`)
		assert.Equal(t, http.StatusOK, s, "repeating %s is idempotent", tc.state)
		assert.Equal(t, tc.state, got["state"])
		for _, next := range []string{tc.other, "accepted"} {
			s, got = call(http.MethodPatch, h, `{"state":"`+next+`"}`)
			assert.Equal(t, http.StatusConflict, s, "%s after %s", next, tc.state)
			assert.Equal(t, "invalidTransition", got["code"])
		}
		s, got = call(http.MethodGet, h, "")
		assert.Equal(t, http.StatusOK, s)
		assert.Equal(t, tc.state, got["state"])
	}
	status, body = call(http.MethodPatch, href, `{"state":"rejected"}`)
	assert.Equal(t, http.StatusConflict, status, "an accepted quote cannot be rejected")
	assert.Equal(t, "invalidTransition", body["code"])
	status, _ = call(http.MethodPatch, href, `{"state":"pendingApproval"}`)
	assert.Equal(t, http.StatusBadRequest, status)

	// A second quote that is left unaccepted past its validity is cancelled and cannot be accepted.
	_, second := call(http.MethodPost, base, `{"cartId":"`+cartID+`"}`)
	secondHref := href[:strings.LastIndex(href, "/")+1] + second["id"].(string)
	time.Sleep(4200 * time.Millisecond)
	_, expired := call(http.MethodGet, secondHref, "")
	assert.Equal(t, "cancelled", expired["state"])
	status, _ = call(http.MethodPatch, secondHref, `{"state":"accepted"}`)
	assert.Equal(t, http.StatusConflict, status)
	status, body = call(http.MethodPatch, secondHref, `{"state":"rejected"}`)
	assert.Equal(t, http.StatusConflict, status, "too late to reject")
	assert.Equal(t, "quoteExpired", body["code"])
	status, body = call(http.MethodPatch, secondHref, `{"state":"cancelled"}`)
	assert.Equal(t, http.StatusOK, status, "an expired quote already reads as cancelled")
	assert.Equal(t, "cancelled", body["state"])

	status, _ = call(http.MethodGet, base+"?relatedParty.id="+customer, "")
	assert.Equal(t, http.StatusOK, status)
}

// newChannel opens a channel on the test broker, closed with the test.
func newChannel(t *testing.T) *amqp.Channel {
	t.Helper()
	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	ch, err := conn.Channel()
	require.NoError(t, err)
	return ch
}

func TestRun_RejectsAnInvalidQuoteValidity(t *testing.T) {
	for _, v := range []string{"soon", "0s", "-1h"} {
		err := run(context.Background(), func(k string) string {
			if k == "QUOTE_VALIDITY" {
				return v
			}
			return testEnv(k)
		})
		require.Error(t, err, v)
		assert.Contains(t, err.Error(), "invalid QUOTE_VALIDITY")
	}
}

func TestRun_RejectsAnInvalidCartReplicaTTL(t *testing.T) {
	for _, v := range []string{"soon", "0s", "-1h"} {
		err := run(context.Background(), func(k string) string {
			if k == "QUOTE_CART_REPLICA_TTL" {
				return v
			}
			return testEnv(k)
		})
		require.Error(t, err, v)
		assert.Contains(t, err.Error(), "invalid QUOTE_CART_REPLICA_TTL")
	}
}

func TestRun_RejectsAnInvalidOutboxRetention(t *testing.T) {
	for _, v := range []string{"soon", "0s", "-1h"} {
		err := run(context.Background(), func(k string) string {
			if k == "QUOTE_OUTBOX_RETENTION" {
				return v
			}
			return testEnv(k)
		})
		require.Error(t, err, v)
		assert.Contains(t, err.Error(), "invalid QUOTE_OUTBOX_RETENTION")
	}
}

func TestRun_PublisherFails(t *testing.T) {
	orig := newPublisher
	newPublisher = func(string) (prabbit.Publisher, error) { return nil, errors.New("broker down") }
	defer func() { newPublisher = orig }()

	err := run(context.Background(), testEnv)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create publisher")
}

// The pruner is wired with the configured ttl and interval: a priced cart is quotable, and once
// its replica row is older than QUOTE_CART_REPLICA_TTL it is pruned and no longer is.
func TestRun_PrunesTheReplicaOfAnAbandonedCart(t *testing.T) {
	oldInterval := cartReplicaPruneInterval
	cartReplicaPruneInterval = 100 * time.Millisecond
	defer func() { cartReplicaPruneInterval = oldInterval }()
	probePort := boundProbePort(t)
	dbURL := newDatabase(t, "quote_ttl")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, func(k string) string {
			switch k {
			case "DB_URL":
				return dbURL
			case "HTTP_PORT":
				return testProbePort
			case "QUOTE_CART_REPLICA_TTL":
				return "3s"
			}
			return testEnv(k)
		})
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	port := probePort()
	waitProbe(t, port, "/healthz", http.StatusOK)

	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	cartID := "cart-" + uuid.NewString()
	quote := func() int {
		resp, err := http.Post("http://127.0.0.1:"+port+"/tmf-api/quoteManagement/v4/quote", "application/json", strings.NewReader(`{"cartId":"`+cartID+`"}`))
		require.NoError(t, err)
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	require.Eventually(t, func() bool {
		_ = pub.Publish(context.Background(), "ex.domain.commerce", prabbit.EvtCartSessionPriced, map[string]any{
			"id": cartID, "version": 1, "items": []map[string]any{{"id": "i", "offeringId": "o", "quantity": 1, "unitAmount": 1, "currency": "EUR"}},
		})
		return quote() == http.StatusCreated
	}, 30*time.Second, 300*time.Millisecond, "the priced cart never reached the replica")

	require.Eventually(t, func() bool { return quote() == http.StatusConflict }, 30*time.Second, 300*time.Millisecond,
		"the replica row of the abandoned cart was never pruned")
}

// The outbox pruner is wired with the configured retention and interval: an accepted quote's
// event is relayed (PUBLISHED) and, once older than QUOTE_OUTBOX_RETENTION, deleted.
func TestRun_PrunesPublishedOutboxRows(t *testing.T) {
	oldInterval := outboxPruneInterval
	outboxPruneInterval = 100 * time.Millisecond
	defer func() { outboxPruneInterval = oldInterval }()
	probePort := boundProbePort(t)
	dbURL := newDatabase(t, "quote_outbox")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, func(k string) string {
			switch k {
			case "DB_URL":
				return dbURL
			case "HTTP_PORT":
				return testProbePort
			case "QUOTE_OUTBOX_RETENTION":
				return "3s"
			}
			return testEnv(k)
		})
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	port := probePort()
	waitProbe(t, port, "/healthz", http.StatusOK)

	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	cartID := "cart-" + uuid.NewString()
	base := "http://127.0.0.1:" + port + "/tmf-api/quoteManagement/v4/quote"
	var href string
	require.Eventually(t, func() bool {
		_ = pub.Publish(context.Background(), "ex.domain.commerce", prabbit.EvtCartSessionPriced, map[string]any{
			"id": cartID, "version": 1, "items": []map[string]any{{"id": "i", "offeringId": "o", "quantity": 1, "unitAmount": 1, "currency": "EUR"}},
		})
		resp, err := http.Post(base, "application/json", strings.NewReader(`{"cartId":"`+cartID+`"}`))
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		var q struct{ Href string }
		_ = json.NewDecoder(resp.Body).Decode(&q)
		href = q.Href
		return resp.StatusCode == http.StatusCreated
	}, 30*time.Second, 300*time.Millisecond, "the priced cart never reached the replica")
	req, err := http.NewRequest(http.MethodPatch, "http://127.0.0.1:"+port+href, strings.NewReader(`{"state":"accepted"}`))
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, _ := db.DB()
	defer func() { _ = sqlDB.Close() }()
	count := func(where string) int64 {
		var n int64
		require.NoError(t, db.Table("outbox_events").Where(where).Count(&n).Error)
		return n
	}
	require.Eventually(t, func() bool { return count("status = 'PUBLISHED'") == 1 }, 30*time.Second, 100*time.Millisecond, "the event was never relayed")
	require.Eventually(t, func() bool { return count("true") == 0 }, 30*time.Second, 200*time.Millisecond, "the published row was never pruned")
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
			case "APP_ENV":
				return "test"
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
			return consumerCount(conn, "q.quote.cart.priced") == 1
		}, 60*time.Second, 200*time.Millisecond, "the quote queue must have a consumer")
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
				return ""
			})

			require.ErrorIs(t, err, erasure.ErrKeysMissing)
			assert.Contains(t, err.Error(), "ERASURE_REF_KEY")
		})
	}
}

// TestRun_ErasesACustomerEndToEnd drives the erasure through the real wiring, as a self-service
// deletion: the customer's quotes exist (one accepted), evt.customer.deleted is published to
// customer.events with X-User-ID, user and Authorization set to the customer's own id, and the
// unaccepted quote and the priced cart are gone, the accepted quote is anonymised, the audit copies
// are redacted and every row the erase wrote is attributed to the system, the pending
// evt.quote.accepted is scrubbed, and evt.privacy.customer.erased reaches privacy.events with the
// correlation id as its only identity header and the HMAC (never the id) in the body. A late priced
// cart for the customer then changes nothing. A malformed body is dead-lettered without a confirmation.
func TestRun_ErasesACustomerEndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "quote_erase_e2e")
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

	ch := newChannel(t)
	for _, x := range []string{"ex.domain.commerce", "customer.events", erasure.ConfirmationExchange} {
		require.NoError(t, ch.ExchangeDeclare(x, "topic", true, false, false, false, nil))
	}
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
	origin := "http://127.0.0.1:" + probePort()
	base := origin + "/tmf-api/quoteManagement/v4/quote"

	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	customer, cartID := "auth0|cust-"+uuid.NewString(), "cart-"+uuid.NewString()
	priced := func() {
		_ = pub.Publish(context.Background(), "ex.domain.commerce", prabbit.EvtCartSessionPriced, map[string]any{
			"id": cartID, "customerId": customer, "status": "Active", "version": 1,
			"items":            []map[string]any{{"id": "i1", "offeringId": "off-1", "quantity": 1, "unitAmount": 10, "currency": "EUR"}},
			"totalPriceAmount": 12.4, "totalNetAmount": 10, "totalTaxAmount": 2.4, "taxRate": 0.24, "totalPriceCurrency": "EUR",
		})
	}
	call := func(method, url, body string) (int, map[string]any) {
		req, err := http.NewRequest(method, url, strings.NewReader(body))
		require.NoError(t, err)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	var accepted map[string]any
	require.Eventually(t, func() bool {
		priced()
		s, b := call(http.MethodPost, base, `{"cartId":"`+cartID+`"}`)
		accepted = b
		return s == http.StatusCreated
	}, 30*time.Second, 500*time.Millisecond, "the priced cart never reached the replica")
	status, _ := call(http.MethodPatch, origin+accepted["href"].(string), `{"state":"accepted"}`)
	require.Equal(t, http.StatusOK, status)
	status, open := call(http.MethodPost, base, `{"cartId":"`+cartID+`"}`)
	require.Equal(t, http.StatusCreated, status)

	// Malformed first (dead-lettered, no confirmation), then the event, twice (a redelivery), each
	// carrying the customer's own identity as a self-service deletion does.
	asCustomer := context.WithValue(context.WithValue(context.WithValue(context.WithValue(context.Background(),
		prabbit.ContextKeyUserID, customer), prabbit.ContextKeyUser, customer),
		prabbit.Key(prabbit.HeaderAuthorization), "Bearer secret-of-"+customer),
		prabbit.ContextKeyCorrelationID, "corr-erase")
	require.NoError(t, pub.Publish(asCustomer, "customer.events", "evt.customer.deleted", map[string]any{"id": 7}))
	for range 2 {
		require.NoError(t, pub.Publish(asCustomer, "customer.events", "evt.customer.deleted", map[string]string{"id": customer}))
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
			assert.Equal(t, "quote", c.Service)
			outcomes = append(outcomes, c.Outcome)
			for k, v := range d.Headers {
				assert.NotContains(t, fmt.Sprint(v), customer, "header %s names the customer", k)
				assert.Contains(t, []string{prabbit.HeaderCorrelationID}, k, "a confirmation carries the correlation id only")
			}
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
	var n int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM quotes WHERE id = ?`, open["id"]).Scan(&n).Error)
	assert.Zero(t, n, "the unaccepted quote is deleted")
	var kept struct{ CustomerID string }
	require.NoError(t, db.Raw(`SELECT customer_id FROM quotes WHERE id = ?`, accepted["id"]).Scan(&kept).Error)
	assert.True(t, erasure.IsTombstoneID(kept.CustomerID), kept.CustomerID)
	require.NoError(t, db.Raw(`SELECT count(*) FROM priced_carts WHERE customer_id = ?`, customer).Scan(&n).Error)
	assert.Zero(t, n)

	// A priced cart that arrives after the erase is dropped.
	for range 3 {
		priced()
	}
	time.Sleep(2 * time.Second)
	require.NoError(t, db.Raw(`SELECT count(*) FROM priced_carts WHERE customer_id = ?`, customer).Scan(&n).Error)
	assert.Zero(t, n, "a late priced cart of an erased customer is not stored")

	// No audit row written by the erase names the customer: the identity of the self-service message
	// (the customer's own id) never reaches the attribution of the erase. Rows written before the
	// erase have their user_name pseudonymised by the erase itself (see the repository tests).
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE original_data::text LIKE ? OR new_data::text LIKE ?`, "%"+customer+"%", "%"+customer+"%").Scan(&n).Error)
	assert.Zero(t, n, "no audit copy holds the customer's data")
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE action = 'D' AND user_name = 'system.quote'`).Scan(&n).Error)
	assert.Positive(t, n, "the delete of the unaccepted quote is attributed to the system")
	require.NoError(t, db.Raw(`SELECT count(*) FROM outbox_events WHERE payload::text LIKE ?`, "%"+customer+"%").Scan(&n).Error)
	assert.Zero(t, n)
}

func mustKeys(t *testing.T) *erasure.Keys {
	t.Helper()
	keys, err := erasure.LoadConsumerKeys(testEnv)
	require.NoError(t, err)
	return keys
}
