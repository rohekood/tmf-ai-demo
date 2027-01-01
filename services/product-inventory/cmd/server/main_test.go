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
		postgres.WithDatabase("product_db"),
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
	var stopIssuer func()
	testIssuer, stopIssuer = apiauthtest.Start()
	defer stopIssuer()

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

// operatorToken is a token of the operator scope (read any product), the way the BFF's and
// Recommendation's service credentials read products.
func operatorToken() string {
	return testIssuer.Token(apiauthtest.Claims{Sub: "test-operator", Scopes: []string{"product:read:any"}})
}

// restGet reads url from the TMF637 API with token ("" sends none).
func restGet(url, token string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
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
		return authEnv(k)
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

// refusedBeforeDB runs the service with env and asserts it refused without ever opening the
// database, by counting calls to the openDB seam rather than matching the error text.
// It swaps the package-level openDB seam, so tests using it must not run in parallel
// (no t.Parallel()).
func refusedBeforeDB(t *testing.T, env func(string) string) error {
	t.Helper()
	orig := openDB
	opened := 0
	openDB = func(d gorm.Dialector, g func(string) string, o ...gorm.Option) (*gorm.DB, error) {
		opened++
		return orig(d, g, o...)
	}
	t.Cleanup(func() { openDB = orig })
	err := run(context.Background(), env)
	require.Error(t, err)
	assert.Zero(t, opened, "refused before any database connection")
	return err
}

func TestRun_RefusesAPlainHttpIssuerInProduction(t *testing.T) {
	err := refusedBeforeDB(t, func(k string) string {
		switch k {
		case "DB_URL":
			// Defence in depth only: the seam counter proves the ordering, not this host.
			return "postgres://unreachable.invalid/db"
		case "AUTH_ISSUER_URL":
			return "http://issuer.example"
		case "APP_ENV":
			return "production"
		}
		return authEnv(k)
	})
	assert.Contains(t, err.Error(), "plain-http")
	assert.Contains(t, err.Error(), "APP_ENV=production")
}

func TestRun_RefusesAPlainHttpIssuerInKubernetes(t *testing.T) {
	err := refusedBeforeDB(t, func(k string) string {
		switch k {
		case "DB_URL":
			// Defence in depth only: the seam counter proves the ordering, not this host.
			return "postgres://unreachable.invalid/db"
		case "AUTH_ISSUER_URL":
			return "http://issuer.example"
		case "KUBERNETES_SERVICE_HOST":
			return "10.0.0.1"
		}
		return authEnv(k)
	})
	assert.Contains(t, err.Error(), "must not run in Kubernetes")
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

// authEnv is the auth configuration every run needs: the test issuer and its audience.
func authEnv(k string) string {
	switch k {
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
	return strings.Replace(testDBURL, "/product_db?", "/"+name+"?", 1)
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
	require.NoError(t, db.Exec("CREATE TABLE products (id int)").Error)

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
		assert.Contains(t, err.Error(), "failed to create consumer q.product.inventory")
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
		assert.Contains(t, err.Error(), "failed to subscribe q.product.inventory to evt.order.management.termination.requested")
	})

	t.Run("create the erasure consumer", func(t *testing.T) {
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
		assert.Contains(t, err.Error(), "failed to create consumer q.product-inventory.customer.erasure")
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
		assert.Contains(t, err.Error(), "failed to subscribe q.product-inventory.customer.erasure to evt.customer.deleted")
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
		assert.Contains(t, err.Error(), "failed to subscribe q.product.inventory to evt.order.management.completed")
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

// TestRun_CreatesProductsEndToEnd drives the real wiring: evt.order.management.completed
// published to ex.domain.order is consumed, its items become products, and they are served by the
// TMF637 REST API per customer. Redeliveries create nothing more, and the saga's own status event
// (which Product Inventory no longer reads) creates nothing.
func TestRun_CreatesProductsEndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "product_e2e")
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
	pubCtx := context.WithValue(context.Background(), prabbit.Key(prabbit.HeaderCorrelationID), "corr-product")
	publish := func(key string) {
		_ = pub.Publish(pubCtx, "ex.domain.order", key, map[string]any{
			"sagaId": sagaID, "orderId": orderID, "cartId": uuid.NewString(), "customerId": customer, "status": "COMPLETED",
			"items": []map[string]any{{"id": "i1", "offeringId": "off-1", "quantity": 2}, {"id": "i2", "offeringId": "off-2"}},
		})
	}
	listURL := "http://127.0.0.1:" + port + "/tmf-api/productInventory/v4/product?relatedParty.id=" + customer
	list := func() []map[string]any {
		resp, err := restGet(listURL, operatorToken())
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var out []map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		return out
	}

	// The queue is provisioned by the consumer asynchronously: an event published before it is
	// bound is dropped, so it is republished until the products appear (the creation is idempotent).
	// The saga's status event is published first: it must create nothing.
	publish(prabbit.EvtOrderSagaStatusChanged)
	require.Eventually(t, func() bool {
		publish(prabbit.EvtOrderManagementCompleted)
		return len(list()) == 2
	}, 30*time.Second, 500*time.Millisecond, "the products of the completed order were not created")

	// Redeliveries create nothing more.
	publish(prabbit.EvtOrderManagementCompleted)
	time.Sleep(2 * time.Second)
	products := list()
	require.Len(t, products, 2, "one product per order item, however often the event is delivered")

	byOffering := map[string]map[string]any{}
	for _, p := range products {
		byOffering[p["productOffering"].(map[string]any)["id"].(string)] = p
	}
	p := byOffering["off-1"]
	require.NotNil(t, p)
	assert.Equal(t, "created", p["status"])
	assert.Equal(t, "Product", p["@type"])
	assert.Equal(t, []any{map[string]any{"id": customer, "role": "customer"}}, p["relatedParty"])
	assert.Equal(t, []any{map[string]any{"name": "quantity", "value": float64(2)}}, p["productCharacteristic"])

	// The API is authenticated end to end with real tokens of the configured issuer: no token, a
	// forged one, an expired one and one for another audience are 401; a customer reads only its
	// own products (a foreign product looks unknown, a foreign list is refused); the operator
	// scope reaches every product.
	productURL := "http://127.0.0.1:" + port + p["href"].(string)
	collection := "http://127.0.0.1:" + port + "/tmf-api/productInventory/v4/product"
	customerToken := func(id string) string {
		return testIssuer.Token(apiauthtest.Claims{Sub: "auth0|" + id, Customer: id, Scopes: []string{"product:read"}})
	}
	status := func(url, token string) int {
		r, err := restGet(url, token)
		require.NoError(t, err)
		_ = r.Body.Close()
		return r.StatusCode
	}
	for name, token := range map[string]string{
		"none":           "",
		"forged":         testIssuer.Token(apiauthtest.Claims{Sub: "u", Scopes: []string{"product:read:any"}, BadSignature: true}),
		"expired":        testIssuer.Token(apiauthtest.Claims{Sub: "u", Scopes: []string{"product:read:any"}, TTL: -time.Hour}),
		"other audience": testIssuer.Token(apiauthtest.Claims{Sub: "u", Scopes: []string{"product:read:any"}, Audience: "http://other/api"}),
	} {
		assert.Equal(t, http.StatusUnauthorized, status(productURL, token), "read with %s token", name)
		assert.Equal(t, http.StatusUnauthorized, status(collection, token), "list with %s token", name)
	}
	assert.Equal(t, http.StatusOK, status(productURL, operatorToken()))
	assert.Equal(t, http.StatusOK, status(productURL, customerToken(customer)), "the owner reads its product")
	assert.Equal(t, http.StatusNotFound, status(productURL, customerToken("someone-else")), "a foreign product looks unknown")
	assert.Equal(t, http.StatusForbidden, status(productURL, testIssuer.Token(apiauthtest.Claims{Sub: "u", Customer: customer})), "no scope")
	assert.Equal(t, http.StatusOK, status(collection, customerToken(customer)), "the owner lists its products")
	assert.Equal(t, http.StatusForbidden, status(collection+"?relatedParty.id=someone-else", customerToken(customer)))
	assert.Equal(t, http.StatusOK, probeStatus(port, "/healthz"), "the probes stay open")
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
			return consumerCount(conn, "q.product.inventory") == 1
		}, 60*time.Second, 200*time.Millisecond, "the product queue must have a consumer")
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

// TestRun_EndsAProductOnTheTerminationEvent drives the real wiring: the products of a completed
// order exist, evt.order.management.termination.requested is published to ex.domain.order, and the
// product named by its delete item becomes terminated with its termination date, while the other
// one stays created. A redelivery changes nothing.
func TestRun_EndsAProductOnTheTerminationEvent(t *testing.T) {
	dbURL := newDatabase(t, "product_terminate")
	orderID, customer := uuid.NewString(), "cust-"+uuid.NewString()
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
	list := func() map[string]map[string]any {
		resp, err := restGet("http://127.0.0.1:"+port+"/tmf-api/productInventory/v4/product?relatedParty.id="+customer, operatorToken())
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		var out []map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		byItem := map[string]map[string]any{}
		for _, p := range out {
			byItem[p["productOrderItem"].([]any)[0].(map[string]any)["orderItemId"].(string)] = p
		}
		return byItem
	}
	require.Eventually(t, func() bool {
		_ = pub.Publish(context.Background(), "ex.domain.order", prabbit.EvtOrderManagementCompleted, map[string]any{
			"sagaId": uuid.NewString(), "orderId": orderID, "customerId": customer,
			"items": []map[string]any{{"id": "i1", "offeringId": "off-1"}, {"id": "i2", "offeringId": "off-2"}},
		})
		return len(list()) == 2
	}, 30*time.Second, 500*time.Millisecond)

	productID := list()["i1"]["id"].(string)
	publish := func() {
		_ = pub.Publish(context.Background(), "ex.domain.order", prabbit.EvtOrderManagementTerminationRequested, map[string]any{
			"sagaId": uuid.NewString(), "orderId": uuid.NewString(), "customerId": customer, "terminationDate": "2026-12-28T10:00:00Z",
			"items": []map[string]any{{"id": "1", "action": "delete", "product": map[string]string{"id": productID}}},
		})
	}
	require.Eventually(t, func() bool {
		publish()
		return list()["i1"]["status"] == "terminated"
	}, 30*time.Second, 500*time.Millisecond, "the product was not terminated")

	publish()
	time.Sleep(time.Second)
	ended, kept := list()["i1"], list()["i2"]
	assert.Equal(t, "2026-12-28T10:00:00Z", ended["terminationDate"])
	assert.Equal(t, "created", kept["status"], "only the named product ends")
	assert.NotContains(t, kept, "terminationDate")
}

// TestRun_ErasesTheCustomerEndToEnd drives the real wiring of docs/architecture/PERSONAL_DATA.md
// section 4: the products of a customer exist, evt.customer.deleted is published to customer.events,
// and from the service's own queue the customer's products get a tombstone owner, the audit copies
// are redacted, the ledger holds the customer's HMAC and evt.privacy.customer.erased is published
// with that HMAC and no id. A late order for the erased customer brings the id back nowhere; a
// malformed body is dead-lettered without retries.
func TestRun_ErasesTheCustomerEndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "product_erase")
	orderID, customer := uuid.NewString(), "cust-"+uuid.NewString()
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
		resp, err := restGet("http://127.0.0.1:"+port+"/tmf-api/productInventory/v4/product?relatedParty.id="+customer, operatorToken())
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		var out []map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		return out
	}
	completed := func(order string) {
		_ = pub.Publish(context.Background(), "ex.domain.order", prabbit.EvtOrderManagementCompleted, map[string]any{
			"sagaId": uuid.NewString(), "orderId": order, "customerId": customer,
			"items": []map[string]any{{"id": "i1", "offeringId": "off-1"}, {"id": "i2", "offeringId": "off-2"}},
		})
	}
	require.Eventually(t, func() bool { completed(orderID); return len(list()) == 2 }, 30*time.Second, 500*time.Millisecond)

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
	assert.Equal(t, "product-inventory", first.Service)
	assert.Equal(t, erasure.OutcomeErased, first.Outcome)
	assert.Equal(t, keys.CustomerRef(customer), first.CustomerRef)
	assert.EqualValues(t, 2, first.Counts["products"])
	assert.Positive(t, first.Counts["audit.logged_actions"])

	assert.Empty(t, list(), "the erased id owns nothing")
	assert.Zero(t, count(`SELECT count(*) FROM products WHERE customer_id = ?`, customer))
	assert.Equal(t, 2, count(`SELECT count(*) FROM products WHERE customer_id LIKE 'erased-%' AND order_id = ?`, orderID), "the order's products are kept, anonymised")
	assert.Zero(t, count(`SELECT count(*) FROM audit.logged_actions WHERE original_data::text LIKE ? OR new_data::text LIKE ? OR query LIKE ?`, "%"+customer+"%", "%"+customer+"%", "%"+customer+"%"))
	assert.Equal(t, 1, count(`SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, keys.CustomerRef(customer)))
	assert.Zero(t, count(`SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, customer), "the ledger never holds the id")
	body, _ := json.Marshal(first)
	assert.NotContains(t, string(body), customer, "the confirmation never carries the id")

	// A late order of the erased customer is stored under a tombstone owner: the id does not come back.
	completed(uuid.NewString())
	require.Eventually(t, func() bool {
		return count(`SELECT count(*) FROM products WHERE customer_id LIKE 'erased-%'`) == 4
	}, 30*time.Second, 200*time.Millisecond, "the late order's products were not stored")
	assert.Zero(t, count(`SELECT count(*) FROM products WHERE customer_id = ?`, customer))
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
		dlq, err := dch.QueueDeclarePassive("q.product-inventory.customer.erasure.dlq", true, false, false, false, nil)
		return err == nil && dlq.Messages == 1
	}, 30*time.Second, 200*time.Millisecond, "the malformed body was not dead-lettered")
}

// contextRecorder is the publisher the service is wired with in the wiring test: it keeps the
// context each publish received, instead of sending anything.
type contextRecorder struct {
	prabbit.Publisher
	got chan context.Context
}

func (r *contextRecorder) Publish(ctx context.Context, _, _ string, _ any) error {
	select {
	case r.got <- ctx:
	default:
	}
	return nil
}

func (r *contextRecorder) Close() error { return nil }

// The service has no outbox: the use case publishes the confirmation itself, and the identity of the
// message being handled (a self-service erase carries the customer's own id and token) must not reach
// the confirmation's headers. That is the kit's guarantee, and holds only if run builds the use case
// with erasure.ConfirmationPublisher rather than the plain publisher.
func TestRun_BuildsTheErasureUseCaseWithTheConfirmationPublisher(t *testing.T) {
	recorder := &contextRecorder{got: make(chan context.Context, 1)}
	orig := newPublisher
	newPublisher = func(string) (prabbit.Publisher, error) { return recorder, nil }
	defer func() { newPublisher = orig }()

	dbURL := newDatabase(t, "product_confirm_wiring")
	customer := "cust-" + uuid.NewString()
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
	probePort()

	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	asCustomer := context.WithValue(context.WithValue(context.WithValue(context.Background(),
		prabbit.Key(prabbit.HeaderUserID), customer),
		prabbit.ContextKeyUser, customer),
		prabbit.Key(prabbit.HeaderAuthorization), "Bearer "+customer)
	asCustomer = context.WithValue(asCustomer, prabbit.ContextKeyCorrelationID, "corr-"+customer)

	var published context.Context
	require.Eventually(t, func() bool {
		_ = pub.Publish(asCustomer, "customer.events", "evt.customer.deleted", map[string]string{"id": customer})
		select {
		case published = <-recorder.got:
			return true
		case <-time.After(time.Second):
			return false
		}
	}, 30*time.Second, 100*time.Millisecond, "no confirmation was published")

	for _, k := range []any{
		prabbit.ContextKeyUserID, prabbit.ContextKeyUser,
		prabbit.Key(prabbit.HeaderUserID), prabbit.Key(prabbit.HeaderUser), prabbit.Key(prabbit.HeaderAuthorization),
	} {
		assert.Empty(t, published.Value(k), "the confirmation's context carries no identity under %v", k)
	}
	assert.Equal(t, "corr-"+customer, published.Value(prabbit.ContextKeyCorrelationID), "the correlation id stays")
}
