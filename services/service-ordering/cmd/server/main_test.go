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
	"tmf/pkg/erasure"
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
	// testIssuer is the token issuer the service under test trusts, started by runTests.
	testIssuer *apiauthtest.Issuer
)

// token mints a token of the test issuer.
func token(sub string, scopes ...string) string {
	return testIssuer.Token(apiauthtest.Claims{Sub: sub, Scopes: scopes})
}

// operatorToken holds every scope the API checks: the token the helpers send.
func operatorToken() string {
	return token("test-operator", "serviceorder:read:any", "serviceorder:create:any", "serviceorder:update:any", "serviceorder:cancel:any")
}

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

	var stopIssuer func()
	testIssuer, stopIssuer = apiauthtest.Start()
	defer stopIssuer()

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
	case "AUTH_ISSUER_URL":
		return testIssuer.URL
	case "AUTH_AUDIENCE":
		return apiauthtest.Audience
	case "APP_ENV":
		// The erasure keys: the public development key, as the tests of every erasing service.
		return "test"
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

// The service does not start without the erasure key outside a development environment: it could
// not tell a customer's erasure from a replay.
func TestRun_RefusesToStartWithoutTheErasureKeyInProduction(t *testing.T) {
	err := run(context.Background(), envWith(map[string]string{
		"DB_URL": newDatabase(t, "ordering_nokey"), "APP_ENV": "staging"}))
	require.Error(t, err)
	assert.ErrorIs(t, err, erasure.ErrKeysMissing)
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

	t.Run("create answer consumer", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(conn *amqp.Connection, ex, queue string, opts ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			if queue == "q.service.ordering.resource" {
				return nil, errors.New("channel refused")
			}
			return orig(conn, ex, queue, opts...)
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.service.ordering.resource")
	})

	t.Run("create activation result consumer", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(conn *amqp.Connection, ex, queue string, opts ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			if queue == "q.service.ordering.activation" {
				return nil, errors.New("channel refused")
			}
			return orig(conn, ex, queue, opts...)
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.service.ordering.activation")
	})

	t.Run("create cancel consumer", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(conn *amqp.Connection, ex, queue string, opts ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			if queue == "q.service.ordering.cancel" {
				return nil, errors.New("channel refused")
			}
			return orig(conn, ex, queue, opts...)
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.service.ordering.cancel")
	})

	t.Run("create ticket consumer", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(conn *amqp.Connection, ex, queue string, opts ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			if queue == "q.service.ordering.assurance" {
				return nil, errors.New("channel refused")
			}
			return orig(conn, ex, queue, opts...)
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.service.ordering.assurance")
	})

	t.Run("create erasure consumer", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(conn *amqp.Connection, ex, queue string, opts ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			if queue == "q.service-ordering.customer.erasure" {
				return nil, errors.New("channel refused")
			}
			return orig(conn, ex, queue, opts...)
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.service-ordering.customer.erasure")
	})

	t.Run("the erasure queue can be renamed", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(conn *amqp.Connection, ex, queue string, opts ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			if queue == "q.renamed.erasure" {
				return nil, errors.New("channel refused")
			}
			return orig(conn, ex, queue, opts...)
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), envWith(map[string]string{
			"DB_URL": newDatabase(t, "ordering_renamed"), "SERVICE_ORDERING_ERASURE_QUEUE": "q.renamed.erasure"}))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.renamed.erasure")
	})

	t.Run("create installation consumer", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(conn *amqp.Connection, ex, queue string, opts ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			if queue == "q.service.ordering.installation" {
				return nil, errors.New("channel refused")
			}
			return orig(conn, ex, queue, opts...)
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), envWith(map[string]string{
			"DB_URL": newDatabase(t, "ordering_install_create"), "SERVICE_ORDERING_INSTALLATION_QUEUE": "q.service.ordering.installation"}))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.service.ordering.installation")
	})

	t.Run("subscribe to the installation visit", func(t *testing.T) {
		// After the command, the two answers, the four results, the cancel, the tickets and the erasure.
		calls, failOn := 0, 11
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return fakeConsumer{calls: &calls, failOn: &failOn}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), envWith(map[string]string{
			"DB_URL": newDatabase(t, "ordering_install_sub"), "SERVICE_ORDERING_INSTALLATION_QUEUE": "q.service.ordering.installation"}))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to subscribe q.service.ordering.installation to evt.order.management.installation.completed")
	})

	t.Run("subscribe to the customer deletion", func(t *testing.T) {
		// After the command, the two answers, the four results, the cancel and the tickets.
		calls, failOn := 0, 10
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return fakeConsumer{calls: &calls, failOn: &failOn}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to subscribe q.service-ordering.customer.erasure to evt.customer.deleted")
	})

	t.Run("subscribe to the resolved tickets", func(t *testing.T) {
		// After the command, the two answers, the four results and the cancel.
		calls, failOn := 0, 9
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return fakeConsumer{calls: &calls, failOn: &failOn}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to subscribe q.service.ordering.assurance to evt.troubleticket.resolved")
	})

	t.Run("subscribe to the product order cancel", func(t *testing.T) {
		// Subscribes are counted across the consumers: the command, the two answers, the four
		// activation and deactivation results, then the cancel.
		calls, failOn := 0, 8
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return fakeConsumer{calls: &calls, failOn: &failOn}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to subscribe q.service.ordering.cancel to evt.order.management.cancelled")
	})

	t.Run("subscribe to an activation result", func(t *testing.T) {
		calls, failOn := 0, 4
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return fakeConsumer{calls: &calls, failOn: &failOn}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to subscribe q.service.ordering.activation to evt.service.")
	})

	t.Run("subscribe to an answer", func(t *testing.T) {
		calls, failOn := 0, 2
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return fakeConsumer{calls: &calls, failOn: &failOn}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to subscribe q.service.ordering.resource to evt.resource.order.")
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
	t.Setenv("AUTH_ISSUER_URL", testIssuer.URL)
	t.Setenv("AUTH_AUDIENCE", apiauthtest.Audience)
	t.Setenv("APP_ENV", "test")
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
	purgeSharedQueues(t)
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		// With the flag off nothing requests resources, so REST drives the states.
		done <- run(ctx, envWith(map[string]string{"DB_URL": dbURL, "HTTP_PORT": testProbePort, "SERVICE_ORDERING_RESOURCE_ALLOCATION": "false"}))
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
	require.Eventually(t, func() bool { return exchangeExists(conn, "ex.domain.service") },
		30*time.Second, 100*time.Millisecond, "the exchange must exist once the service runs")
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
		publishRouted(t, conn, "ex.domain.service", "cmd.service.order.create", body)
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
		req.Header.Set("Authorization", "Bearer "+operatorToken())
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

	// Repeating a move announces nothing.
	require.Equal(t, http.StatusOK, send(http.MethodPatch, order, map[string]any{"state": "inProgress"}, nil))
	noEvent("a repeated move")

	require.Equal(t, http.StatusOK, send(http.MethodPatch, order, map[string]any{"state": "completed"}, &o))
	key, got = nextEvent()
	assert.Equal(t, "evt.service.order.state.changed", key)
	assert.Equal(t, "completed", got["state"])
	assert.Equal(t, "inProgress", got["previousState"])
	assert.NotEmpty(t, got["completionDate"])
	assert.Equal(t, "completed", o["serviceOrderItem"].([]any)[0].(map[string]any)["state"])

	// A completed order is final: neither a cancel nor a move out of it is allowed, and neither announces anything.
	require.Equal(t, http.StatusConflict, send(http.MethodPatch, order, map[string]any{"state": "cancelled"}, nil))
	require.Equal(t, http.StatusConflict, send(http.MethodPost, "/tmf-api/serviceOrdering/v4/cancelServiceOrder", map[string]any{"serviceOrder": map[string]any{"id": id}}, nil))
	noEvent("a forbidden move")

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

func TestRun_InvalidResourceAllocationSetting(t *testing.T) {
	err := run(context.Background(), envWith(map[string]string{"SERVICE_ORDERING_RESOURCE_ALLOCATION": "maybe"}))

	assert.EqualError(t, err, `SERVICE_ORDERING_RESOURCE_ALLOCATION must be true or false, got "maybe"`)
}

func TestResourceAllocationEnabled(t *testing.T) {
	for value, want := range map[string]bool{"": true, "true": true, "1": true, "false": false, "0": false} {
		got, err := resourceAllocationEnabled(value)
		require.NoError(t, err, value)
		assert.Equal(t, want, got, value)
	}
}

func TestRun_InvalidOutboxRetention(t *testing.T) {
	err := run(context.Background(), envWith(map[string]string{"SERVICE_ORDERING_OUTBOX_RETENTION": "soon"}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "SERVICE_ORDERING_OUTBOX_RETENTION")
}

func TestRun_InvalidFulfilmentTimeoutSettings(t *testing.T) {
	for _, name := range []string{"SERVICE_ORDERING_FULFILMENT_TIMEOUT", "SERVICE_ORDERING_FULFILMENT_INTERVAL", "SERVICE_ORDERING_INSTALLATION_TIMEOUT"} {
		err := run(context.Background(), envWith(map[string]string{name: "0"}))

		require.Error(t, err, name)
		assert.Contains(t, err.Error(), name)
	}
}

// purgeSharedQueues empties the queues the service declares on the shared broker, once the test
// has stopped it, so a command or answer left over by one test is never consumed by the next.
// A queue that does not exist is skipped. Each purge uses a fresh channel, because a failed
// passive declare closes its channel.
func purgeSharedQueues(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		conn, err := amqp.Dial(testRabbitURL)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for _, name := range []string{"q.service.ordering", "q.service.ordering.resource", "q.service.ordering.resource.dlq", "q.service.ordering.cancel", "q.service.ordering.cancel.dlq", "q.service.ordering.activation", "q.service.ordering.activation.dlq", "q.service.ordering.assurance", "q.service.ordering.assurance.dlq", "q.service-ordering.customer.erasure", "q.service-ordering.customer.erasure.dlq", "q.service.ordering.installation", "q.service.ordering.installation.dlq"} {
			ch, err := conn.Channel()
			if err != nil {
				return
			}
			if _, err := ch.QueuePurge(name, false); err != nil {
				_ = ch.Close()
				continue
			}
			_ = ch.Close()
		}
	})
}

// publishRouted publishes the body once it is routed to a queue. The service declares and binds its
// queue after it starts, so a mandatory publish that comes back unroutable is retried on a fresh
// channel; once it is accepted it is never sent again.
func publishRouted(t *testing.T, conn *amqp.Connection, exchange, key string, body []byte) {
	t.Helper()
	require.Eventually(t, func() bool {
		ch, err := conn.Channel()
		if err != nil {
			return false
		}
		defer func() { _ = ch.Close() }()
		if err := ch.Confirm(false); err != nil {
			return false
		}
		returns := ch.NotifyReturn(make(chan amqp.Return, 1))
		confirms := ch.NotifyPublish(make(chan amqp.Confirmation, 1))
		if err := ch.PublishWithContext(context.Background(), exchange, key, true, false,
			amqp.Publishing{ContentType: "application/json", Body: body}); err != nil {
			return false
		}
		select {
		case c := <-confirms:
			// A returned message is delivered before its ack.
			select {
			case <-returns:
				return false
			default:
				return c.Ack
			}
		case <-time.After(5 * time.Second):
			return false
		}
	}, 30*time.Second, 100*time.Millisecond, "the command was never routed to a queue")
}

// exchangeExists reports whether the exchange is declared, on a fresh channel because a failed
// passive declare closes the channel it ran on.
func exchangeExists(conn *amqp.Connection, name string) bool {
	ch, err := conn.Channel()
	if err != nil {
		return false
	}
	defer func() { _ = ch.Close() }()
	return ch.ExchangeDeclarePassive(name, "topic", true, false, false, false, nil) == nil
}

// TestRun_FailsAnOrderWhoseResourceOrderIsNeverAnswered runs the monitor for real: with nobody
// answering (no queue takes the resource command), the order fails after the configured limit with
// a reason and its release is queued.
func TestRun_FailsAnOrderWhoseResourceOrderIsNeverAnswered(t *testing.T) {
	dbURL := newDatabase(t, "ordering_timeout")
	purgeSharedQueues(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"DB_URL": dbURL, "HTTP_PORT": testProbePort,
			"SERVICE_ORDERING_FULFILMENT_TIMEOUT": "2s", "SERVICE_ORDERING_FULFILMENT_INTERVAL": "200ms"}))
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()
	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()
	require.Eventually(t, func() bool { return exchangeExists(conn, "ex.domain.service") }, 30*time.Second, 100*time.Millisecond)
	require.NoError(t, ch.ExchangeDeclare("ex.domain.resource", "topic", true, false, false, false, nil))

	ext := "po-" + uuid.NewString()
	order, err := json.Marshal(map[string]any{"externalId": ext, "orderId": ext, "sagaId": "saga-1",
		"serviceOrderItem": []map[string]any{{"id": "i1.2", "action": "add", "productOrderItemId": "i1",
			"service": map[string]any{"serviceSpecification": map[string]any{"id": "RFS_GPON", "@referredType": "ResourceFacingServiceSpecification"}}}}})
	require.NoError(t, err)
	var row struct{ State, Reason string }
	publishRouted(t, conn, "ex.domain.service", "cmd.service.order.create", order)
	require.Eventually(t, func() bool {
		_ = db.Raw("SELECT state, reason FROM service_orders WHERE external_id = ?", ext).Scan(&row).Error
		return row.State == "failed"
	}, 60*time.Second, 300*time.Millisecond, "the order did not time out")
	assert.Equal(t, "fulfilment timed out: resource allocation gave no answer within 2s", row.Reason)
	var releases int64
	require.NoError(t, db.Raw("SELECT count(*) FROM outbox_events WHERE routing_key = 'cmd.resource.order.cancel'").Scan(&releases).Error)
	assert.EqualValues(t, 1, releases)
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

// TestRun_ResourceAllocationEndToEnd drives the fulfilment step through the broker, with the test
// playing Resource Allocation: a decomposed order with two GPON access services becomes inProgress
// and sends one cmd.resource.order.create per service on ex.domain.resource (mandatory, so it waits
// in the outbox until a queue is bound), the answers evt.resource.order.completed|failed drive the
// state, a failure gives the other service's resources back with cmd.resource.order.cancel, and a
// redelivered or unknown answer changes nothing.
func TestRun_ResourceAllocationEndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "ordering_alloc")
	purgeSharedQueues(t)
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
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()

	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()
	require.Eventually(t, func() bool { return exchangeExists(conn, "ex.domain.service") }, 30*time.Second, 100*time.Millisecond)
	require.NoError(t, ch.ExchangeDeclare("ex.domain.resource", "topic", true, false, false, false, nil))

	// Nobody takes resource commands yet: the create is returned as unroutable and kept for a retry.
	ext := "po-" + uuid.NewString()
	rfs := func(id string) map[string]any {
		return map[string]any{"id": id, "action": "add", "productOrderItemId": "i1",
			"service": map[string]any{"serviceSpecification": map[string]any{"id": "RFS_GPON", "@referredType": "ResourceFacingServiceSpecification"}}}
	}
	order, err := json.Marshal(map[string]any{"externalId": ext, "orderId": ext, "sagaId": "saga-1",
		"serviceOrderItem": []map[string]any{rfs("i1.2"), rfs("i1.3")}})
	require.NoError(t, err)
	publish := func(exchange, key string, body []byte) {
		t.Helper()
		require.NoError(t, ch.PublishWithContext(context.Background(), exchange, key, false, false,
			amqp.Publishing{ContentType: "application/json", Body: body}))
	}
	var id string
	publishRouted(t, conn, "ex.domain.service", "cmd.service.order.create", order)
	require.Eventually(t, func() bool {
		return db.Raw("SELECT id FROM service_orders WHERE external_id = ?", ext).Scan(&id).Error == nil && id != ""
	}, 30*time.Second, 200*time.Millisecond, "the create command was not consumed")
	require.Eventually(t, func() bool {
		var n int64
		_ = db.Raw("SELECT count(*) FROM outbox_events WHERE routing_key = 'cmd.resource.order.create' AND attempts > 0").Scan(&n).Error
		return n == 2
	}, 30*time.Second, 100*time.Millisecond, "an unroutable resource command must be retried, not dropped")

	// Resource Allocation's queue appears: the retries are delivered (backoff 5s).
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(q.Name, "cmd.resource.order.#", "ex.domain.resource", false, nil))
	cmds, err := ch.Consume(q.Name, "", true, true, false, false, nil)
	require.NoError(t, err)
	type resourceCmd struct {
		ExternalID string `json:"externalId"`
		OrderItem  []struct {
			Resource struct {
				ResourceSpecification struct{ ID string } `json:"resourceSpecification"`
			} `json:"resource"`
		} `json:"orderItem"`
		ResourceOrder struct {
			ExternalID string `json:"externalId"`
		} `json:"resourceOrder"`
		CancellationReason string `json:"cancellationReason"`
	}
	next := func() (string, resourceCmd) {
		t.Helper()
		select {
		case d := <-cmds:
			var c resourceCmd
			require.NoError(t, json.Unmarshal(d.Body, &c))
			return d.RoutingKey, c
		case <-time.After(30 * time.Second):
			t.Fatal("no resource command within 30s")
			return "", resourceCmd{}
		}
	}
	keys := map[string]bool{}
	for range 2 {
		key, c := next()
		assert.Equal(t, "cmd.resource.order.create", key)
		require.Len(t, c.OrderItem, 3)
		assert.Equal(t, "RS_PORT", c.OrderItem[0].Resource.ResourceSpecification.ID)
		keys[c.ExternalID] = true
	}
	assert.Equal(t, map[string]bool{id + ":i1.2": true, id + ":i1.3": true}, keys)

	state := func() (state, reason string) {
		var row struct{ State, Reason string }
		require.NoError(t, db.Raw("SELECT state, reason FROM service_orders WHERE id = ?", id).Scan(&row).Error)
		return row.State, row.Reason
	}
	answer := func(key, externalID, reason string) {
		t.Helper()
		body, err := json.Marshal(map[string]any{"resourceOrder": map[string]any{"id": uuid.NewString(), "externalId": externalID, "reason": reason}})
		require.NoError(t, err)
		publish("ex.domain.resource", key, body)
	}
	waitState := func(want, reason string) {
		t.Helper()
		require.Eventually(t, func() bool { s, r := state(); return s == want && r == reason }, 30*time.Second, 50*time.Millisecond,
			"service order did not reach %s %q", want, reason)
	}
	s, _ := state()
	assert.Equal(t, "inProgress", s)

	// An answer for an order somebody else requested, and the first of two answers, change nothing.
	answer("evt.resource.order.completed", "somebody-elses", "")
	answer("evt.resource.order.completed", id+":i1.3", "")
	answer("evt.resource.order.completed", id+":i1.3", "")
	require.Eventually(t, func() bool {
		var n int64
		_ = db.Raw("SELECT count(*) FROM resource_requests WHERE external_id = ? AND state = 'completed'", id+":i1.3").Scan(&n).Error
		return n == 1
	}, 30*time.Second, 50*time.Millisecond)
	s, _ = state()
	assert.Equal(t, "inProgress", s)

	// The other one fails: the order fails and the completed one is given back.
	answer("evt.resource.order.failed", id+":i1.2", "no free resource of RS_ONT in the pool")
	waitState("failed", "resource allocation failed: no free resource of RS_ONT in the pool")
	key, c := next()
	assert.Equal(t, "cmd.resource.order.cancel", key)
	assert.Equal(t, id+":i1.3", c.ResourceOrder.ExternalID)
	assert.Equal(t, "resource allocation failed: no free resource of RS_ONT in the pool", c.CancellationReason)

	// Service Activation's command queue (the test plays it): the activation commands are mandatory
	// and arrive here once the last resource order of an order is allocated.
	aq, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(aq.Name, "cmd.service.activation.create", "ex.domain.service", false, nil))
	acts, err := ch.Consume(aq.Name, "", true, true, false, false, nil)
	require.NoError(t, err)
	type activationCmd struct {
		ExternalID           string `json:"externalId"`
		ServiceOrderID       string `json:"serviceOrderId"`
		ItemID               string `json:"itemId"`
		ServiceSpecification struct {
			ID string `json:"id"`
		} `json:"serviceSpecification"`
	}
	nextActivation := func() activationCmd {
		t.Helper()
		select {
		case d := <-acts:
			assert.Equal(t, "cmd.service.activation.create", d.RoutingKey)
			var c activationCmd
			require.NoError(t, json.Unmarshal(d.Body, &c))
			return c
		case <-time.After(30 * time.Second):
			t.Fatal("no activation command within 30s")
			return activationCmd{}
		}
	}
	activationResult := func(key string, c activationCmd, reason string) {
		t.Helper()
		body, err := json.Marshal(map[string]any{"serviceActivation": map[string]any{
			"id": uuid.NewString(), "externalId": c.ExternalID, "serviceOrderId": c.ServiceOrderID, "itemId": c.ItemID, "reason": reason}})
		require.NoError(t, err)
		publish("ex.domain.service", key, body)
	}
	orderState := func(orderID string) (string, string) {
		var row struct{ State, Reason string }
		require.NoError(t, db.Raw("SELECT state, reason FROM service_orders WHERE id = ?", orderID).Scan(&row).Error)
		return row.State, row.Reason
	}
	waitOrder := func(orderID, want, reason string) {
		t.Helper()
		require.Eventually(t, func() bool { s, r := orderState(orderID); return s == want && r == reason }, 30*time.Second, 50*time.Millisecond,
			"service order did not reach %s %q", want, reason)
	}

	// A second order whose only service is allocated, activated and tested: it completes only then.
	ext2 := "po-" + uuid.NewString()
	order2, err := json.Marshal(map[string]any{"externalId": ext2, "serviceOrderItem": []map[string]any{rfs("i1.2")}})
	require.NoError(t, err)
	publish("ex.domain.service", "cmd.service.order.create", order2)
	key, c = next()
	assert.Equal(t, "cmd.resource.order.create", key)
	var id2 string
	require.NoError(t, db.Raw("SELECT id FROM service_orders WHERE external_id = ?", ext2).Scan(&id2).Error)
	require.Equal(t, id2+":i1.2", c.ExternalID)
	answer("evt.resource.order.completed", c.ExternalID, "")
	act2 := nextActivation()
	assert.Equal(t, id2+":i1.2", act2.ExternalID)
	assert.Equal(t, id2, act2.ServiceOrderID)
	assert.Equal(t, "RFS_GPON", act2.ServiceSpecification.ID)
	waitOrder(id2, "inProgress", "")
	// A result nobody here asked for changes nothing; the real one completes the order, once.
	activationResult("evt.service.activation.completed", activationCmd{ExternalID: "somebody-elses"}, "")
	activationResult("evt.service.activation.completed", act2, "")
	activationResult("evt.service.activation.completed", act2, "")
	require.Eventually(t, func() bool {
		req, err := http.NewRequest(http.MethodGet, base+"/tmf-api/serviceOrdering/v4/serviceOrder/"+id2, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+operatorToken())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		var o struct{ State string }
		return json.NewDecoder(resp.Body).Decode(&o) == nil && o.State == "completed"
	}, 30*time.Second, 50*time.Millisecond)

	// A third order whose activation fails: the order fails with the reason and gives its resources back.
	ext3 := "po-" + uuid.NewString()
	order3, err := json.Marshal(map[string]any{"externalId": ext3, "serviceOrderItem": []map[string]any{rfs("i1.2")}})
	require.NoError(t, err)
	publish("ex.domain.service", "cmd.service.order.create", order3)
	key, c = next()
	assert.Equal(t, "cmd.resource.order.create", key)
	var id3 string
	require.NoError(t, db.Raw("SELECT id FROM service_orders WHERE external_id = ?", ext3).Scan(&id3).Error)
	answer("evt.resource.order.completed", c.ExternalID, "")
	act3 := nextActivation()
	activationResult("evt.service.activation.failed", act3, "post-activation test failed: no sync")
	waitOrder(id3, "failed", "service activation failed: post-activation test failed: no sync")
	key, c = next()
	assert.Equal(t, "cmd.resource.order.cancel", key)
	assert.Equal(t, id3+":i1.2", c.ResourceOrder.ExternalID)

	// A malformed activation result is dead-lettered like a malformed answer.
	publish("ex.domain.service", "evt.service.activation.failed", []byte("not json"))
	require.Eventually(t, func() bool {
		dlq, err := ch.QueueDeclarePassive("q.service.ordering.activation.dlq", true, false, false, false, nil)
		return err == nil && dlq.Messages == 1
	}, 60*time.Second, 200*time.Millisecond)

	// A malformed answer is dead-lettered, not retried forever.
	publish("ex.domain.resource", "evt.resource.order.completed", []byte("not json"))
	require.Eventually(t, func() bool {
		dlq, err := ch.QueueDeclarePassive("q.service.ordering.resource.dlq", true, false, false, false, nil)
		return err == nil && dlq.Messages == 1
	}, 60*time.Second, 200*time.Millisecond)
}

// TestRun_CancelsTheServiceOrderOfACancelledProductOrder runs the consumer of
// evt.order.management.cancelled through a real broker: the service order whose externalId is the
// event's orderId is cancelled and its resource order is given back (cmd.resource.order.cancel
// through the outbox), a redelivery and an event for another order change nothing, and an event
// that cannot be processed is dead-lettered.
func TestRun_CancelsTheServiceOrderOfACancelledProductOrder(t *testing.T) {
	dbURL := newDatabase(t, "ordering_cancel")
	purgeSharedQueues(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"DB_URL": dbURL, "HTTP_PORT": testProbePort}))
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()
	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()
	require.Eventually(t, func() bool { return exchangeExists(conn, "ex.domain.order") }, 30*time.Second, 100*time.Millisecond)

	create := func(ext string) string {
		t.Helper()
		body, err := json.Marshal(map[string]any{"externalId": ext, "orderId": ext, "sagaId": "saga-1",
			"serviceOrderItem": []map[string]any{{"id": "i1.2", "action": "add", "productOrderItemId": "i1",
				"service": map[string]any{"serviceSpecification": map[string]any{"id": "RFS_GPON", "@referredType": "ResourceFacingServiceSpecification"}}}}})
		require.NoError(t, err)
		publishRouted(t, conn, "ex.domain.service", "cmd.service.order.create", body)
		var id string
		require.Eventually(t, func() bool {
			return db.Raw("SELECT id FROM service_orders WHERE external_id = ?", ext).Scan(&id).Error == nil && id != ""
		}, 30*time.Second, 100*time.Millisecond, "the create command was not consumed")
		return id
	}
	state := func(id string) (state, reason string) {
		var row struct{ State, CancellationReason string }
		require.NoError(t, db.Raw("SELECT state, cancellation_reason FROM service_orders WHERE id = ?", id).Scan(&row).Error)
		return row.State, row.CancellationReason
	}
	cancelled := func(ext, result string) []byte {
		body, err := json.Marshal(map[string]string{"sagaId": uuid.NewString(), "orderId": ext, "customerId": "cust-1", "result": result})
		require.NoError(t, err)
		return body
	}

	mine, other := "po-"+uuid.NewString(), "po-"+uuid.NewString()
	id, otherID := create(mine), create(other)
	// Events that cancel no service order of ours, then the one that does, twice (a redelivery).
	publishRouted(t, conn, "ex.domain.order", "evt.order.management.cancelled", cancelled("po-unknown", "cancelled"))
	publishRouted(t, conn, "ex.domain.order", "evt.order.management.cancelled", cancelled(other, "not_found"))
	for range 2 {
		publishRouted(t, conn, "ex.domain.order", "evt.order.management.cancelled", cancelled(mine, "cancelled"))
	}
	require.Eventually(t, func() bool { s, _ := state(id); return s == "cancelled" }, 30*time.Second, 50*time.Millisecond, "the service order was not cancelled")
	_, reason := state(id)
	assert.Equal(t, "the product order was cancelled", reason)
	s, _ := state(otherID)
	assert.Equal(t, "inProgress", s, "the other order is untouched")

	// The malformed event comes last: once it is dead-lettered the events before it were handled.
	publishRouted(t, conn, "ex.domain.order", "evt.order.management.cancelled", []byte("not json"))
	require.Eventually(t, func() bool {
		dlq, err := ch.QueueDeclarePassive("q.service.ordering.cancel.dlq", true, false, false, false, nil)
		return err == nil && dlq.Messages == 1
	}, 60*time.Second, 200*time.Millisecond)
	var releases int64
	require.NoError(t, db.Raw("SELECT count(*) FROM outbox_events WHERE routing_key = 'cmd.resource.order.cancel'").Scan(&releases).Error)
	assert.EqualValues(t, 1, releases, "one release, for the cancelled order only, whatever the redelivery")
	var cancelledEvents int64
	require.NoError(t, db.Raw("SELECT count(*) FROM outbox_events WHERE routing_key = 'evt.service.order.state.changed' AND payload->'serviceOrder'->>'state' = 'cancelled'").Scan(&cancelledEvents).Error)
	assert.EqualValues(t, 1, cancelledEvents)
}

// TestRun_RecordsTheInstallationVisitOfAProductOrder runs the opt-in consumer of
// evt.order.management.installation.completed through a real broker: the visit is stored per
// product order (a redelivery and a second work order change nothing), and an event that cannot
// be processed is dead-lettered.
func TestRun_RecordsTheInstallationVisitOfAProductOrder(t *testing.T) {
	dbURL := newDatabase(t, "ordering_install")
	purgeSharedQueues(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"DB_URL": dbURL, "HTTP_PORT": testProbePort,
			"SERVICE_ORDERING_INSTALLATION_QUEUE": "q.service.ordering.installation"}))
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()
	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()
	require.Eventually(t, func() bool { return exchangeExists(conn, "ex.domain.order") }, 30*time.Second, 100*time.Millisecond)

	visit := func(order, workOrder string) []byte {
		body, err := json.Marshal(map[string]string{"sagaId": uuid.NewString(), "orderId": order, "customerId": "cust-1", "state": "completed",
			"workOrderId": workOrder, "date": "2026-12-30T10:00:00Z"})
		require.NoError(t, err)
		return body
	}
	mine := "po-" + uuid.NewString()
	for _, wo := range []string{"wo-1", "wo-1", "wo-2"} {
		publishRouted(t, conn, "ex.domain.order", "evt.order.management.installation.completed", visit(mine, wo))
	}
	// The malformed event comes last: once it is dead-lettered the visits before it were handled.
	publishRouted(t, conn, "ex.domain.order", "evt.order.management.installation.completed", []byte("not json"))
	require.Eventually(t, func() bool {
		dlq, err := ch.QueueDeclarePassive("q.service.ordering.installation.dlq", true, false, false, false, nil)
		return err == nil && dlq.Messages == 1
	}, 60*time.Second, 200*time.Millisecond)
	var rows []struct{ OrderID, WorkOrderID string }
	require.NoError(t, db.Raw("SELECT order_id, work_order_id FROM installations").Scan(&rows).Error)
	assert.Equal(t, []struct{ OrderID, WorkOrderID string }{{mine, "wo-1"}}, rows, "one visit per product order, the first stands")
}

// TestRun_ErasesTheOrdersOfADeletedCustomer runs the consumer of evt.customer.deleted through a real
// broker: the customer's order is anonymised (tombstone id, no place), the confirmation is queued in the
// outbox and relayed, a late command of the erased customer is stored anonymised, and a malformed body
// is dead-lettered.
func TestRun_ErasesTheOrdersOfADeletedCustomer(t *testing.T) {
	dbURL := newDatabase(t, "ordering_erase")
	purgeSharedQueues(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"DB_URL": dbURL, "HTTP_PORT": testProbePort}))
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()
	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()
	require.Eventually(t, func() bool { return exchangeExists(conn, "customer.events") }, 30*time.Second, 100*time.Millisecond)

	// Customer Management binds the confirmation queue in production (definitions.json); the test
	// broker has none, so the test plays it.
	require.NoError(t, ch.ExchangeDeclare("privacy.events", "topic", true, false, false, false, nil))
	confirmations, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(confirmations.Name, "evt.privacy.customer.erased", "privacy.events", false, nil))

	customer := uuid.NewString()
	create := func(ext string) {
		t.Helper()
		body, err := json.Marshal(map[string]any{"externalId": ext, "orderId": ext, "sagaId": "saga-1", "customerId": customer,
			"serviceOrderItem": []map[string]any{{"id": "i1.1", "action": "add", "productOrderItemId": "i1",
				"service": map[string]any{"serviceSpecification": map[string]any{"id": "CFS_HSI"},
					"serviceCharacteristic": []map[string]string{{"name": "SiteID", "value": "place-77"}, {"name": "QoS", "value": "BE"}}}}}})
		require.NoError(t, err)
		publishRouted(t, conn, "ex.domain.service", "cmd.service.order.create", body)
	}
	owner := func(ext string) (owner, characteristics string) {
		var row struct{ CustomerID, Characteristics string }
		// The schema may not exist yet while the service starts, and the order not yet: empty then.
		_ = db.Raw(`SELECT o.customer_id, i.characteristics::text AS characteristics FROM service_orders o
			JOIN service_order_items i ON i.service_order_id = o.id WHERE o.external_id = ?`, ext).Scan(&row).Error
		return row.CustomerID, row.Characteristics
	}
	first := "po-" + uuid.NewString()
	create(first)
	require.Eventually(t, func() bool { o, _ := owner(first); return o == customer }, 30*time.Second, 100*time.Millisecond, "the create command was not consumed")
	_, chars := owner(first)
	require.Contains(t, chars, "place-77")

	// Twice: a redelivery changes nothing and is confirmed again.
	for range 2 {
		publishRouted(t, conn, "customer.events", "evt.customer.deleted", []byte(`{"id":"`+customer+`"}`))
	}
	require.Eventually(t, func() bool { o, _ := owner(first); return strings.HasPrefix(o, "erased-") }, 30*time.Second, 50*time.Millisecond, "the customer was not erased")
	_, chars = owner(first)
	assert.NotContains(t, chars, "place-77")
	assert.Contains(t, chars, "QoS")
	require.Eventually(t, func() bool {
		var n int64
		return db.Raw("SELECT count(*) FROM outbox_events WHERE routing_key = 'evt.privacy.customer.erased' AND status = 'PUBLISHED'").Scan(&n).Error == nil && n == 2
	}, 30*time.Second, 100*time.Millisecond, "one confirmation per delivery is relayed to privacy.events")
	var bodies []string
	require.Eventually(t, func() bool {
		if msg, ok, _ := ch.Get(confirmations.Name, true); ok {
			bodies = append(bodies, string(msg.Body))
		}
		return len(bodies) == 2
	}, 30*time.Second, 50*time.Millisecond)
	assert.Contains(t, bodies[0]+bodies[1], `"outcome":"erased"`)
	assert.Contains(t, bodies[0]+bodies[1], `"outcome":"nothing_found"`)
	assert.NotContains(t, bodies[0]+bodies[1], customer)

	// A command of the erased customer that arrives late is stored under a tombstone id.
	late := "po-" + uuid.NewString()
	create(late)
	require.Eventually(t, func() bool { o, _ := owner(late); return strings.HasPrefix(o, "erased-") }, 30*time.Second, 100*time.Millisecond, "the late order was not anonymised")
	_, chars = owner(late)
	assert.NotContains(t, chars, "place-77")

	// The malformed event comes last: once it is dead-lettered the events before it were handled.
	publishRouted(t, conn, "customer.events", "evt.customer.deleted", []byte("not json"))
	require.Eventually(t, func() bool {
		dlq, err := ch.QueueDeclarePassive("q.service-ordering.customer.erasure.dlq", true, false, false, false, nil)
		return err == nil && dlq.Messages == 1
	}, 60*time.Second, 200*time.Millisecond)
}

// TestRun_RetriesTheFailedOrderOfAResolvedFalloutTicket runs the consumer of evt.troubleticket.resolved
// through a real broker: a serviceOrderFailed ticket resolved with retry places one new service order
// for the product order (<orderId>:retry:<ticketId>, the failed order's items, fulfilment started), however
// many times the event is delivered; another ticket, another code and another service order change
// nothing, and an event that cannot be processed is dead-lettered.
func TestRun_RetriesTheFailedOrderOfAResolvedFalloutTicket(t *testing.T) {
	dbURL := newDatabase(t, "ordering_retry")
	purgeSharedQueues(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"DB_URL": dbURL, "HTTP_PORT": testProbePort}))
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()
	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()
	require.Eventually(t, func() bool { return exchangeExists(conn, "ex.domain.resource") }, 30*time.Second, 100*time.Millisecond)
	// The test plays Assurance: its exchange is not declared by the service.
	require.NoError(t, ch.ExchangeDeclare("ex.domain.assurance", "topic", true, false, false, false, nil))

	productOrder := uuid.NewString()
	body, err := json.Marshal(map[string]any{"externalId": productOrder, "orderId": productOrder, "sagaId": "saga-1", "customerId": "cust-1",
		"serviceOrderItem": []map[string]any{{"id": "i1.2", "action": "add", "productOrderItemId": "i1",
			"service": map[string]any{"serviceSpecification": map[string]any{"id": "RFS_GPON", "@referredType": "ResourceFacingServiceSpecification"}}}}})
	require.NoError(t, err)
	publishRouted(t, conn, "ex.domain.service", "cmd.service.order.create", body)
	var failedID string
	require.Eventually(t, func() bool {
		return db.Raw("SELECT id FROM service_orders WHERE external_id = ?", productOrder).Scan(&failedID).Error == nil && failedID != ""
	}, 30*time.Second, 100*time.Millisecond)
	answer, err := json.Marshal(map[string]any{"resourceOrder": map[string]any{"id": uuid.NewString(), "externalId": failedID + ":i1.2", "reason": "no port"}})
	require.NoError(t, err)
	publishRouted(t, conn, "ex.domain.resource", "evt.resource.order.failed", answer)
	require.Eventually(t, func() bool {
		var s string
		return db.Raw("SELECT state FROM service_orders WHERE id = ?", failedID).Scan(&s).Error == nil && s == "failed"
	}, 30*time.Second, 50*time.Millisecond)

	ticket := uuid.NewString()
	resolved := func(id, source, code, serviceOrderID string) []byte {
		b, err := json.Marshal(map[string]any{"troubleTicket": map[string]any{"id": id, "source": source, "status": "resolved",
			"resolutionCode": code, "orderId": productOrder, "serviceOrderId": serviceOrderID}})
		require.NoError(t, err)
		return b
	}
	publish := func(b []byte) { publishRouted(t, conn, "ex.domain.assurance", "evt.troubleticket.resolved", b) }
	// Not a retry: another source, another code, a service order that did not fail (the failed one's
	// ticket is the only one that retries). Then the retry, delivered three times, two at once.
	publish(resolved(uuid.NewString(), "orderHeld", "retry", failedID))
	publish(resolved(uuid.NewString(), "serviceOrderFailed", "fixed-by-hand", failedID))
	publish(resolved(uuid.NewString(), "manual", "retry", failedID))
	for range 3 {
		publish(resolved(ticket, "serviceOrderFailed", "retry", failedID))
	}
	// The malformed event comes last: once it is dead-lettered the events before it were handled.
	publish([]byte("not json"))
	publish(resolved(uuid.NewString(), "serviceOrderFailed", "retry", uuid.NewString()))
	require.Eventually(t, func() bool {
		dlq, err := ch.QueueDeclarePassive("q.service.ordering.assurance.dlq", true, false, false, false, nil)
		return err == nil && dlq.Messages == 2
	}, 60*time.Second, 200*time.Millisecond, "a malformed event and one for an unknown service order are dead-lettered")

	var orders []struct{ ExternalID, OrderID, SagaID, CustomerID, State string }
	require.NoError(t, db.Raw("SELECT external_id, order_id, saga_id, customer_id, state FROM service_orders ORDER BY created_at").Scan(&orders).Error)
	require.Len(t, orders, 2, "the failed order and one retry, whatever the deliveries")
	assert.Equal(t, "failed", orders[0].State)
	assert.Equal(t, productOrder+":retry:"+ticket, orders[1].ExternalID)
	assert.Equal(t, productOrder, orders[1].OrderID, "Order Management reads orderId")
	assert.Equal(t, "saga-1", orders[1].SagaID)
	assert.Equal(t, "cust-1", orders[1].CustomerID)
	assert.Equal(t, "inProgress", orders[1].State, "its fulfilment started")
	var items int64
	require.NoError(t, db.Raw("SELECT count(*) FROM service_order_items i JOIN service_orders o ON o.id = i.service_order_id WHERE o.external_id = ? AND i.specification_id = 'RFS_GPON' AND i.item_id = 'i1.2'",
		productOrder+":retry:"+ticket).Scan(&items).Error)
	assert.EqualValues(t, 1, items, "the items of the failed order")
	var announced int64
	require.NoError(t, db.Raw("SELECT count(*) FROM outbox_events WHERE routing_key = 'evt.service.order.state.changed' AND payload->'serviceOrder'->>'externalId' = ? AND payload->'serviceOrder'->>'state' = 'acknowledged'",
		productOrder+":retry:"+ticket).Scan(&announced).Error)
	assert.EqualValues(t, 1, announced, "announced once")
	var requests int64
	require.NoError(t, db.Raw("SELECT count(*) FROM outbox_events WHERE routing_key = 'cmd.resource.order.create'").Scan(&requests).Error)
	assert.EqualValues(t, 2, requests, "one resource order for the failed order and one for the retry")
}
