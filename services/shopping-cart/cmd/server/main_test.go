package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tmf/pkg/health"
	"tmf/pkg/outbox"
	"tmf/pkg/porttest"
	prabbit "tmf/pkg/rabbitmq"
	"tmf/pkg/rabbitmq/rabbittest"
	"tmf/services/shopping-cart/internal/adapter/worker"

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
		postgres.WithDatabase("cart_db"),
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

func TestPortOf(t *testing.T) {
	p, err := portOf(func(string) string { return "" })
	require.NoError(t, err)
	assert.Equal(t, defaultHealthPort, p)
	for _, ok := range []string{"1", "9090", "65535"} {
		p, err = portOf(func(string) string { return ok })
		require.NoError(t, err, ok)
		assert.Equal(t, ok, p)
	}
}

func TestPortOf_RejectsInvalidPorts(t *testing.T) {
	for _, bad := range []string{"0", "-1", "65536", "99999", "http", "80.5", " 80"} {
		_, err := portOf(func(string) string { return bad })
		require.Error(t, err, bad)
		assert.Contains(t, err.Error(), "invalid HTTP_PORT")
	}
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

func TestRun_RejectsAnInvalidOutboxRetentionBeforeConnecting(t *testing.T) {
	for _, bad := range []string{"soon", "0s", "-1h"} {
		err := run(context.Background(), func(k string) string {
			switch k {
			case "DB_URL":
				return "postgres://unreachable.invalid/db"
			case "SHOPPING_CART_OUTBOX_RETENTION":
				return bad
			}
			return ""
		})
		require.Error(t, err, bad)
		assert.Contains(t, err.Error(), "SHOPPING_CART_OUTBOX_RETENTION", bad)
	}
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
	assert.Contains(t, err.Error(), "failed to start health server")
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

// seedPrice stores the price the cart syncs from the catalog for an offering: an add without a
// qualification session is refused for an offering that has none. The service migrates its schema
// as it starts, so the insert is retried until the table exists.
func seedPrice(t *testing.T, db *gorm.DB, offeringID string) {
	t.Helper()
	require.Eventually(t, func() bool {
		return db.Exec("INSERT INTO product_prices (id, unit_amount, currency, updated_at) VALUES (?, 10, 'EUR', now()) ON CONFLICT DO NOTHING", offeringID).Error == nil
	}, 30*time.Second, 100*time.Millisecond, "product_prices never accepted the seeded price")
}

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
	return strings.Replace(testDBURL, "/cart_db?", "/"+name+"?", 1)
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
	require.NoError(t, db.Exec("CREATE TABLE carts (id int)").Error)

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

func TestRun_RPCClientFails(t *testing.T) {
	orig := newRPCClient
	newRPCClient = func(string, ...prabbit.RPCClientOption) (*prabbit.RPCClient, error) {
		return nil, errors.New("rpc down")
	}
	defer func() { newRPCClient = orig }()

	err := run(context.Background(), testEnv)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create RPC client")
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
	creates := []struct {
		name string
		n    int
		want string
	}{
		{"command consumer", 1, "failed to create consumer"},
		{"catalog consumer", 2, "failed to create catalog consumer"},
		{"rpc consumer", 3, "failed to create rpc consumer"},
	}
	for _, tc := range creates {
		t.Run(tc.name, func(t *testing.T) {
			n := 0
			orig := newConsumerFunc
			newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
				n++
				if n == tc.n {
					return nil, errors.New("channel refused")
				}
				return fakeConsumer{calls: new(int), failOn: new(int)}, nil
			}
			defer func() { newConsumerFunc = orig }()

			err := run(context.Background(), testEnv)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}

	subs := []struct {
		name string
		n    int
		want string
	}{
		{"add command", 1, "failed to subscribe cmds"},
		{"remove command", 2, "failed to subscribe remove cmd"},
		{"price update command", 3, "failed to subscribe price update cmd"},
		{"catalog events", 4, "failed to subscribe catalog events"},
		{"session rpc", 5, "failed to subscribe rpc"},
		{"cart get rpc", 6, "failed to subscribe query.cart.get rpc"},
	}
	for _, tc := range subs {
		t.Run("subscribe "+tc.name, func(t *testing.T) {
			calls, failOn := 0, tc.n
			orig := newConsumerFunc
			newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
				return fakeConsumer{calls: &calls, failOn: &failOn}, nil
			}
			defer func() { newConsumerFunc = orig }()

			err := run(context.Background(), testEnv)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// TestRun_ConsumedUserReachesAuditRow publishes a real cart command carrying a user header and
// checks that the consumer's context carries it to app.current_user, so the audit trigger
// records the caller instead of "system".
func TestRun_ConsumedUserReachesAuditRow(t *testing.T) {
	dbURL := newDatabase(t, "audit_e2e")
	env := func(k string) string {
		if k == "DB_URL" {
			return dbURL
		}
		return testEnv(k)
	}
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()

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
	// Publishing to a missing exchange closes the channel, so declare it (as the service does).
	require.NoError(t, pub.DeclareTopicExchange("ex.domain.commerce", true, false, false, false))

	cartID, offeringID := uuid.New().String(), uuid.New().String()
	seedPrice(t, db, offeringID)
	pubCtx := context.WithValue(context.Background(), prabbit.Key(prabbit.HeaderUserID), "alice")
	cmd := map[string]any{"cartId": cartID, "offeringId": offeringID, "quantity": 1}

	var users []string
	// The service binds its queue asynchronously, so republish until the cart row shows up.
	require.Eventually(t, func() bool {
		_ = pub.Publish(pubCtx, "ex.domain.commerce", prabbit.CmdCartItemAdd, cmd)
		err := db.Raw(`SELECT DISTINCT user_name FROM audit.logged_actions
			WHERE table_name = 'carts' AND new_data->>'id' = ?`, cartID).Scan(&users).Error
		return err == nil && len(users) > 0
	}, 30*time.Second, 500*time.Millisecond)

	assert.Equal(t, []string{"alice"}, users)
}

// TestRun_ConsumedUserAndCorrelationReachTheRelayedEvent drives the real wiring end to end: a
// command consumed with a user, a correlation id and an Authorization header makes the service
// write an outbox row, which its outbox worker relays through the real RabbitMQ publisher. The
// row and the relayed message carry the user and the correlation id and never the token
// (docs/design/01 s.4.2, GAP-012).
func TestRun_ConsumedUserAndCorrelationReachTheRelayedEvent(t *testing.T) {
	dbURL := newDatabase(t, "outbox_hdr_e2e")
	env := func(k string) string {
		if k == "DB_URL" {
			return dbURL
		}
		return testEnv(k)
	}
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()

	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	require.NoError(t, pub.DeclareTopicExchange("ex.domain.commerce", true, false, false, false))

	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(q.Name, prabbit.EvtCartSessionUpdated, "ex.domain.commerce", false, nil))
	deliveries, err := ch.Consume(q.Name, "", true, true, false, false, nil)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, env) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()

	const token = "Bearer eyJ.secret.token"
	cartID, offeringID := uuid.New().String(), uuid.New().String()
	seedPrice(t, db, offeringID)
	pubCtx := context.WithValue(context.Background(), prabbit.Key(prabbit.HeaderUserID), "auth0|alice")
	pubCtx = context.WithValue(pubCtx, prabbit.Key(prabbit.HeaderCorrelationID), "corr-e2e")
	pubCtx = context.WithValue(pubCtx, prabbit.Key(prabbit.HeaderAuthorization), token)
	cmd := map[string]any{"cartId": cartID, "offeringId": offeringID, "quantity": 1}

	var rowHeaders string
	// The service binds its queue asynchronously, so republish until the outbox row shows up.
	require.Eventually(t, func() bool {
		_ = pub.Publish(pubCtx, "ex.domain.commerce", prabbit.CmdCartItemAdd, cmd)
		err := db.Raw(`SELECT COALESCE(headers::text, '') FROM outbox_events WHERE topic = ? AND payload->>'id' = ? LIMIT 1`,
			prabbit.EvtCartSessionUpdated, cartID).Scan(&rowHeaders).Error
		return err == nil && rowHeaders != ""
	}, 30*time.Second, 500*time.Millisecond)

	assert.JSONEq(t, `{"user":"auth0|alice","X-User-ID":"auth0|alice","X-Correlation-ID":"corr-e2e"}`, rowHeaders)
	var leaked int
	require.NoError(t, db.Raw(`SELECT count(*) FROM outbox_events WHERE headers::text ILIKE '%authorization%'
		OR headers::text LIKE '%secret%' OR payload::text LIKE '%secret%'`).Scan(&leaked).Error)
	assert.Zero(t, leaked, "an outbox row holds the Authorization or token")

	// Events of other tests share the exchange: pick this cart's.
	timeout := time.After(30 * time.Second)
	for {
		select {
		case d := <-deliveries:
			var evt struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(d.Body, &evt) != nil || evt.ID != cartID {
				continue
			}
			assert.Equal(t, "auth0|alice", d.Headers[prabbit.HeaderUser])
			assert.Equal(t, "auth0|alice", d.Headers[prabbit.HeaderUserID])
			assert.Equal(t, "corr-e2e", d.Headers[prabbit.HeaderCorrelationID])
			assert.NotContains(t, d.Headers, prabbit.HeaderAuthorization, "the relayed event carries an Authorization header")
			return
		case <-timeout:
			t.Fatal("the outbox worker did not relay the event")
		}
	}
}

// brokerConnectionNames lists the connection_name of every connection on the broker.
func brokerConnectionNames(t *testing.T, rmq *rabbitmq.RabbitMQContainer) []string {
	t.Helper()
	base, err := rmq.PortEndpoint(context.Background(), "15672/tcp", "http")
	if err != nil {
		t.Fatal(err)
	}
	names, err := rabbittest.ConnectionNames(base)
	if err != nil {
		t.Fatal(err)
	}
	return names
}

// The production failure: the broker drops the service's connections while it runs. The service
// must keep working afterwards, not just stay up: the three consumers are rebuilt on the
// reconnected connection (an add-item command creates a cart again, a catalog queue and the RPC
// queue have a consumer again) and the publisher redials (the RPC reply goes through it). Runs
// against a broker this test owns: close_all_connections drops every client connection on it.
func TestRun_ResumesConsumingAndPublishingAfterBrokerConnectionLoss(t *testing.T) {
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

	dbURL := newDatabase(t, "reconnect_e2e")
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(runCtx, func(k string) string {
			switch k {
			case "DB_URL":
				return dbURL
			case "RABBITMQ_URL":
				return url
			case "HTTP_PORT":
				return testProbePort
			}
			return ""
		})
	}()
	port := probePort()

	dial := func() *amqp.Connection {
		var conn *amqp.Connection
		require.Eventually(t, func() bool {
			var err error
			conn, err = amqp.Dial(url)
			return err == nil
		}, 30*time.Second, 100*time.Millisecond)
		return conn
	}

	// roundTrip adds an item to a new cart through the command queue (the cart row proves the
	// command was consumed) and fetches the cart through the RPC queue (the reply is published
	// through the service's publisher). The queues are bound when the consumers start, and a
	// message published before that is unroutable, so the requests are repeated.
	roundTrip := func() {
		t.Helper()
		conn := dial()
		defer func() { _ = conn.Close() }()
		ch, err := conn.Channel()
		require.NoError(t, err)
		q, err := ch.QueueDeclare("", false, true, true, false, nil)
		require.NoError(t, err)
		replies, err := ch.Consume(q.Name, "", true, true, false, false, nil)
		require.NoError(t, err)
		// Publishing to a missing exchange closes the channel, so publish on a separate one that
		// is reopened as needed and keep the reply consumer's channel safe.
		pch, err := conn.Channel()
		require.NoError(t, err)

		cartID, offeringID := uuid.New().String(), uuid.New().String()
		seedPrice(t, db, offeringID)
		add := func() {
			body, _ := json.Marshal(map[string]any{"cartId": cartID, "offeringId": offeringID, "quantity": 1})
			// The exchange is declared by the consumers; ignore the publish while it is missing.
			_ = pch.PublishWithContext(ctx, "ex.domain.commerce", prabbit.CmdCartItemAdd, false, false,
				amqp.Publishing{ContentType: "application/json", Body: body})
		}
		get := func() {
			body, _ := json.Marshal(map[string]any{"cartId": cartID})
			_ = pch.PublishWithContext(ctx, "ex.domain.commerce", prabbit.QueryCartGet, false, false,
				amqp.Publishing{ContentType: "application/json", ReplyTo: q.Name, CorrelationId: "rpc", Body: body})
		}
		deadline := time.After(60 * time.Second)
		retry := time.NewTicker(time.Second)
		defer retry.Stop()
		add()
		for {
			select {
			case _, ok := <-replies:
				require.True(t, ok, "reply channel closed")
				return
			case <-retry.C:
				if pch.IsClosed() {
					pch, err = conn.Channel()
					require.NoError(t, err)
				}
				add()
				var n int64
				if db.Raw("SELECT count(*) FROM carts WHERE id = ?", cartID).Scan(&n).Error == nil && n > 0 {
					get()
				}
			case <-deadline:
				t.Fatal("no reply: the service did not consume or publish")
			}
		}
	}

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
			conn := dial()
			defer func() { _ = conn.Close() }()
			return consumerCount(conn, "q.cart.commands") == 1 && consumerCount(conn, "q.cart.catalog.sync") == 1 &&
				consumerCount(conn, "q.cart.rpc.v2") == 1
		}, 60*time.Second, 200*time.Millisecond, "every cart queue must have a consumer")
	}

	waitConsumers()
	roundTrip()
	waitProbe(t, port, "/readyz", http.StatusOK)
	require.Eventually(t, func() bool {
		names := brokerConnectionNames(t, rmq)
		return slices.Contains(names, connectionName) && slices.Contains(names, publisherConnectionName) &&
			slices.Contains(names, rpcConnectionName)
	}, 30*time.Second, 200*time.Millisecond, "connection names in the broker UI")

	code, _, err := rmq.Exec(ctx, []string{"rabbitmqctl", "close_all_connections", "test"})
	require.NoError(t, err)
	require.Equal(t, 0, code)

	// While the supervisor rebuilds the connection the service is not ready (readiness, /health
	// alike) but stays alive: a broker outage must not make the orchestrator kill the pod.
	waitProbe(t, port, "/readyz", http.StatusServiceUnavailable)
	assert.Equal(t, http.StatusServiceUnavailable, probeStatus(port, "/health"))
	assert.Equal(t, http.StatusOK, probeStatus(port, "/healthz"))

	waitConsumers()
	roundTrip()
	waitProbe(t, port, "/readyz", http.StatusOK)

	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("run did not stop after the context was cancelled")
	}
}

// backendCount is the number of server backends on the database of db's connection, not
// counting db's own.
func backendCount(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRow("SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid()").Scan(&n))
	return n
}

// TestRun_ClosesTheDatabasePool: once run returns, none of its database connections remain.
// The probe connection is the only one left, so a leaked pool shows in pg_stat_activity.
func TestRun_ClosesTheDatabasePool(t *testing.T) {
	dbURL := newDatabase(t, "pool_close")
	probeDB, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	probe, err := probeDB.DB()
	require.NoError(t, err)
	defer func() { _ = probe.Close() }()
	probe.SetMaxOpenConns(1)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, func(k string) string {
			if k == "DB_URL" {
				return dbURL
			}
			return testEnv(k)
		})
	}()

	// run holds pool connections while it runs (the outbox worker polls the database).
	require.Eventually(t, func() bool { return backendCount(t, probe) > 0 }, 30*time.Second, 100*time.Millisecond)
	cancel()
	require.NoError(t, <-done)
	// The server reaps a closed connection's backend shortly after the client hangs up.
	require.Eventually(t, func() bool { return backendCount(t, probe) == 0 }, 10*time.Second, 50*time.Millisecond,
		"database connections left after run returned: the pool was not closed")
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

// TestRun_WaitsForTheOutboxPruner: run starts the pruner of published outbox rows and does not
// return before it has stopped (same choreography as TestRun_WaitsForTheOutboxWorker).
func TestRun_WaitsForTheOutboxPruner(t *testing.T) {
	started := make(chan struct{})
	ctxEnded := make(chan struct{})
	release := make(chan struct{})
	stopped := make(chan struct{})
	old := runOutboxPruner
	runOutboxPruner = func(ctx context.Context, _ *outbox.Pruner) {
		close(started)
		<-ctx.Done()
		close(ctxEnded)
		<-release
		close(stopped)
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
	select {
	case <-stopped:
	default:
		t.Fatal("run returned before the outbox pruner stopped")
	}
}

// TestRun_PrunesPublishedOutboxRows runs the service with a short retention: a published row
// older than it is deleted and a fresh published row is not (PENDING survival is the worker
// test's: the live relay would publish, then prune, a PENDING row here).
func TestRun_PrunesPublishedOutboxRows(t *testing.T) {
	url := newDatabase(t, "prune")
	oldInterval := outboxPruneInterval
	outboxPruneInterval = 100 * time.Millisecond
	defer func() { outboxPruneInterval = oldInterval }()
	env := func(k string) string {
		switch k {
		case "DB_URL":
			return url
		case "SHOPPING_CART_OUTBOX_RETENTION":
			return "1h"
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

	db, err := gorm.Open(gormPostgres.Open(url), &gorm.Config{})
	require.NoError(t, err)
	t.Cleanup(func() { sqlDB, _ := db.DB(); _ = sqlDB.Close() })
	insert := func(id, status, age string) {
		// The service migrates as it starts, so the insert is retried until the table exists.
		require.Eventually(t, func() bool {
			return db.Exec("INSERT INTO outbox_events (id, topic, payload, status, created_at) VALUES (?, 'x', '{}', ?, NOW() - ?::interval)", id, status, age).Error == nil
		}, 30*time.Second, 100*time.Millisecond)
	}
	const oldID, freshID = "00000000-0000-0000-0000-0000000000b1", "00000000-0000-0000-0000-0000000000b2"
	insert(freshID, "PUBLISHED", "0 seconds")
	insert(oldID, "PUBLISHED", "30 days")
	count := func(id string) (n int64) {
		require.NoError(t, db.Raw("SELECT count(*) FROM outbox_events WHERE id = ?", id).Scan(&n).Error)
		return n
	}

	require.Eventually(t, func() bool { return count(oldID) == 0 }, 30*time.Second, 100*time.Millisecond, "the old published row was not pruned")
	assert.EqualValues(t, 1, count(freshID))
}

// TestRun_PriceUpdateCommandIsConsumedAndStaleVersionsAreDropped drives the Pricing hand-back
// through the real broker: cmd.cart.price.update reaches HandleUpdatePrice (it is bound and
// subscribed), prices the cart item for the version it names, and an answer for a version the
// cart has moved past is dropped (docs/design/03_cart_pricing_flow.md s.4).
func TestRun_PriceUpdateCommandIsConsumedAndStaleVersionsAreDropped(t *testing.T) {
	dbURL := newDatabase(t, "price_update_e2e")
	env := func(k string) string {
		if k == "DB_URL" {
			return dbURL
		}
		return testEnv(k)
	}
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()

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
	require.NoError(t, pub.DeclareTopicExchange("ex.domain.commerce", true, false, false, false))

	cartID, offeringID := uuid.New().String(), uuid.New().String()
	seedPrice(t, db, offeringID)
	// Wait for the command queue's consumer, so the single add below is not published before the
	// queue is bound and consumed (republishing would add more items and move the version).
	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.Eventually(t, func() bool {
		ch, err := conn.Channel()
		if err != nil {
			return false
		}
		q, err := ch.QueueDeclarePassive("q.cart.commands", true, false, false, false, nil)
		if err != nil {
			return false // the failed passive declare closed ch
		}
		_ = ch.Close()
		return q.Consumers == 1
	}, 30*time.Second, 100*time.Millisecond)
	require.NoError(t, pub.Publish(context.Background(), "ex.domain.commerce", prabbit.CmdCartItemAdd,
		map[string]any{"cartId": cartID, "offeringId": offeringID, "quantity": 1}))

	var item struct {
		ID      string
		Version int
	}
	require.Eventually(t, func() bool {
		return db.Raw(`SELECT i.id, c.version FROM cart_items i JOIN carts c ON c.id = i.cart_id
			WHERE c.id = ?`, cartID).Scan(&item).Error == nil && item.ID != ""
	}, 30*time.Second, 100*time.Millisecond)

	answer := func(version int, unitPrice float64) map[string]any {
		return map[string]any{
			"cartId": cartID, "forVersion": version,
			"itemPrices": []map[string]any{{"itemId": item.ID, "unitPrice": unitPrice, "currency": "EUR"}},
			"totalPrice": map[string]any{"amount": unitPrice, "currency": "EUR"},
		}
	}
	unitAmount := func() float64 {
		var v float64
		require.NoError(t, db.Raw("SELECT unit_amount FROM cart_items WHERE id = ?", item.ID).Scan(&v).Error)
		return v
	}
	send := func(a map[string]any) {
		require.NoError(t, pub.Publish(context.Background(), "ex.domain.commerce", prabbit.CmdCartPriceUpdate, a))
	}

	// The price-update binding may still be in flight; the good answer is repeated until applied
	// (applying it twice is harmless). The stale answer follows it on the same queue and is
	// handled after it.
	require.Eventually(t, func() bool {
		send(answer(item.Version, 42.5))
		return unitAmount() == 42.5
	}, 30*time.Second, 500*time.Millisecond, "the answer for the cart's version was not applied")
	send(answer(item.Version-1, 1.11))
	send(answer(item.Version, 43))
	require.Eventually(t, func() bool { return unitAmount() == 43 }, 30*time.Second, 100*time.Millisecond)

	// The audit log records every row version the cart item had: the stale price never was one.
	var stale int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions
		WHERE table_name = 'cart_items' AND new_data->>'id' = ? AND (new_data->>'unit_amount')::numeric = 1.11`, item.ID).Scan(&stale).Error)
	assert.Zero(t, stale, "an answer for an outdated cart version must be dropped")
}

func TestPricingOptions(t *testing.T) {
	for _, inline := range []string{"", "inline"} {
		opts, err := pricingOptions(inline)
		require.NoError(t, err)
		assert.Empty(t, opts, "%q keeps the cart pricing items itself", inline)
	}
	opts, err := pricingOptions("pricing")
	require.NoError(t, err)
	assert.Len(t, opts, 1)

	_, err = pricingOptions("Pricing ")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "CART_PRICING_SOURCE")
}

func TestRun_RejectsAnInvalidPricingSourceBeforeConnecting(t *testing.T) {
	err := run(context.Background(), func(k string) string {
		switch k {
		case "DB_URL":
			return "postgres://unreachable.invalid/db"
		case "CART_PRICING_SOURCE":
			return "bogus"
		}
		return ""
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "CART_PRICING_SOURCE")
}

func TestConfiguratorOptions(t *testing.T) {
	opts, err := configuratorOptions("", time.Second)
	require.NoError(t, err)
	assert.Empty(t, opts, "an empty URL turns the check off")

	for _, ok := range []string{"http://product-configurator:8080", "https://cfg.example/"} {
		opts, err = configuratorOptions(ok, time.Second)
		require.NoError(t, err)
		assert.Len(t, opts, 1)
	}
	for _, bad := range []string{"product-configurator:8080", "ftp://x", "http://", "://", "/relative"} {
		_, err = configuratorOptions(bad, time.Second)
		require.Error(t, err, bad)
		assert.Contains(t, err.Error(), "CART_CONFIGURATOR_URL")
	}
}

func TestRun_RejectsAnInvalidConfiguratorURLBeforeConnecting(t *testing.T) {
	err := run(context.Background(), func(k string) string {
		switch k {
		case "DB_URL":
			return "postgres://unreachable.invalid/db"
		case "CART_CONFIGURATOR_URL":
			return "nonsense"
		}
		return ""
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "CART_CONFIGURATOR_URL")
}
