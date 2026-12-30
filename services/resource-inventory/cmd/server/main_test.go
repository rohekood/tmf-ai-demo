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

// token mints a token of the test issuer: the subject, the customer claim and the scopes given.
func token(sub, customer string, scopes ...string) string {
	return testIssuer.Token(apiauthtest.Claims{Sub: sub, Customer: customer, Scopes: scopes})
}

// operatorToken holds the scope the API checks: the token the helpers send.
func operatorToken() string { return token("test-operator", "", "resource:read:any") }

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

	var stopIssuer func()
	testIssuer, stopIssuer = apiauthtest.Start()
	defer stopIssuer()

	ctx := context.Background()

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
	require.NoError(t, db.Exec("CREATE TABLE resources (id int)").Error)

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
		assert.Contains(t, err.Error(), "failed to create consumer q.resource.inventory")
	})

	t.Run("create the activation consumer", func(t *testing.T) {
		created := 0
		orig := newConsumerFunc
		newConsumerFunc = func(_ *amqp.Connection, _, queue string, _ ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			created++
			if queue == "q.resource.inventory.activation" {
				return nil, errors.New("channel refused")
			}
			calls, failOn := 0, 0
			return fakeConsumer{calls: &calls, failOn: &failOn}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), testEnv)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.resource.inventory.activation")
		assert.GreaterOrEqual(t, created, 2)
	})

	for _, tc := range []struct {
		failOn int
		queue  string
		key    string
	}{
		{1, "q.resource.inventory", "evt.resource.order.completed"},
		{2, "q.resource.inventory", "evt.resource.order.cancelled"},
		{3, "q.resource.inventory.activation", "evt.service.activation.completed"},
	} {
		t.Run("subscribe "+tc.key, func(t *testing.T) {
			calls, failOn := 0, tc.failOn
			orig := newConsumerFunc
			newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
				return fakeConsumer{calls: &calls, failOn: &failOn}, nil
			}
			defer func() { newConsumerFunc = orig }()

			err := run(context.Background(), testEnv)

			require.Error(t, err)
			assert.Contains(t, err.Error(), "failed to subscribe "+tc.queue+" to "+tc.key)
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

// TestRun_RecordsResourcesEndToEnd drives the real wiring: evt.resource.order.completed published
// to ex.domain.resource is consumed, a completed resource order's add items become reserved
// resources, the TMF639 REST API serves them with its filters, and evt.resource.order.cancelled
// retires them. Redeliveries create nothing more, and an order cancelled before its completion
// arrives stays retired.
func TestRun_RecordsResourcesEndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "resource_e2e")
	orderID, lateOrderID := uuid.NewString(), uuid.NewString()
	spec := "RS_E2E_" + uuid.NewString()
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
	pubCtx := context.WithValue(context.Background(), prabbit.Key(prabbit.HeaderCorrelationID), "corr-resource")
	publish := func(key, id, state string) {
		_ = pub.Publish(pubCtx, "ex.domain.resource", key, map[string]any{
			"resourceOrder": map[string]any{
				"id": id, "externalId": "so-1:" + id, "state": state,
				"orderItem": []map[string]any{
					{"id": "1", "action": "add", "state": state, "resource": map[string]any{
						"id": "pool-1-" + id, "name": "OLT-01/1/1", "resourceSpecification": map[string]any{"id": spec}}},
					{"id": "2", "action": "add", "state": state, "resource": map[string]any{
						"id": "pool-2-" + id, "name": "ONT-0001", "resourceSpecification": map[string]any{"id": spec}}},
				},
			},
		})
	}
	list := func(query string) []map[string]any {
		resp, err := authGet("http://127.0.0.1:" + port + "/tmf-api/resourceInventoryManagement/v4/resource?resourceSpecification.id=" + spec + query)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var out []map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		return out
	}

	// The queue is provisioned by the consumer asynchronously: an event published before it is
	// bound is dropped, so it is republished until the resources appear (the creation is
	// idempotent). Failed orders have no binding and create nothing.
	publish("evt.resource.order.failed", uuid.NewString(), "failed")
	require.Eventually(t, func() bool {
		publish("evt.resource.order.completed", orderID, "completed")
		return len(list("")) == 2
	}, 30*time.Second, 500*time.Millisecond, "the resources of the completed resource order were not recorded")

	// Redeliveries create nothing more.
	publish("evt.resource.order.completed", orderID, "completed")
	publish("evt.resource.order.completed", orderID, "completed")
	time.Sleep(2 * time.Second)
	resources := list("")
	require.Len(t, resources, 2, "one resource per add item, however often the event is delivered")

	byName := map[string]map[string]any{}
	for _, r := range resources {
		byName[r["name"].(string)] = r
	}
	r := byName["OLT-01/1/1"]
	require.NotNil(t, r)
	assert.Equal(t, "reserved", r["lifecycleState"])
	assert.Equal(t, "reserved", r["resourceStatus"])
	assert.Equal(t, "Resource", r["@type"])
	assert.Equal(t, map[string]any{"id": spec}, r["resourceSpecification"])
	assert.Equal(t, []any{map[string]any{"name": "poolResourceId", "value": "pool-1-" + orderID}}, r["resourceCharacteristic"])
	assert.Equal(t, map[string]any{"id": orderID, "itemId": "1", "externalId": "so-1:" + orderID}, r["resourceOrder"])
	assert.Len(t, list("&lifecycleState=reserved&name=ONT-0001"), 1, "the filters apply")
	assert.Empty(t, list("&lifecycleState=retired"))

	resp, err := authGet("http://127.0.0.1:" + port + r["href"].(string))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	// Cancelled: both resources are retired, once. A repeated cancellation and a late redelivery of
	// the completion change nothing.
	publish("evt.resource.order.cancelled", orderID, "cancelled")
	require.Eventually(t, func() bool { return len(list("&lifecycleState=retired")) == 2 }, 30*time.Second, 200*time.Millisecond)
	publish("evt.resource.order.cancelled", orderID, "cancelled")
	publish("evt.resource.order.completed", orderID, "completed")
	time.Sleep(2 * time.Second)
	assert.Len(t, list("&lifecycleState=retired"), 2)
	assert.Empty(t, list("&lifecycleState=reserved"), "a late completion does not revive a retired resource")
	assert.Len(t, list(""), 2)

	// A cancellation that overtakes its completion leaves retired resources.
	publish("evt.resource.order.cancelled", lateOrderID, "cancelled")
	publish("evt.resource.order.completed", lateOrderID, "completed")
	require.Eventually(t, func() bool { return len(list("")) == 4 }, 30*time.Second, 200*time.Millisecond)
	time.Sleep(2 * time.Second)
	assert.Len(t, list("&lifecycleState=retired"), 4)
	assert.Empty(t, list("&lifecycleState=reserved"))
}

// TestRun_ActivationPutsTheResourcesInService drives the activation flow on the real wiring:
// evt.service.activation.completed on ex.domain.service moves the resources whose externalId is the
// activation's externalId (<service order id>:<item id>) in service, once per event; a redelivery
// changes nothing; an activation seen before the completion of its resource order is applied when
// the completion arrives; the cancellation that follows a failed activation (service ordering
// gives the resources back) retires resources that are in service; and an activation of another
// item, or a failed one, moves nothing.
func TestRun_ActivationPutsTheResourcesInService(t *testing.T) {
	dbURL := newDatabase(t, "activation_e2e")
	spec := "RS_ACT_E2E_" + uuid.NewString()
	soID := uuid.NewString()
	order1, order2, order3 := uuid.NewString(), uuid.NewString(), uuid.NewString()
	ext := map[string]string{order1: soID + ":1", order2: soID + ":2", order3: soID + ":3"}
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
	resourceEvent := func(key, id string) {
		_ = pub.Publish(pubCtx, "ex.domain.resource", key, map[string]any{
			"resourceOrder": map[string]any{
				"id": id, "externalId": ext[id], "state": "completed",
				"orderItem": []map[string]any{{"id": "1", "action": "add", "state": "completed", "resource": map[string]any{
					"id": "pool-" + id, "name": "PORT-" + id, "resourceSpecification": map[string]any{"id": spec}}}},
			},
		})
	}
	activation := func(externalID, state string) {
		key := "evt.service.activation." + state
		_ = pub.Publish(pubCtx, "ex.domain.service", key, map[string]any{
			"serviceActivation": map[string]any{"id": uuid.NewString(), "externalId": externalID, "serviceOrderId": soID, "itemId": "1", "state": state},
		})
	}
	stateOf := func(id string) string {
		resp, err := authGet("http://127.0.0.1:" + port + "/tmf-api/resourceInventoryManagement/v4/resource?resourceSpecification.id=" + spec + "&name=PORT-" + id)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		var out []map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		if len(out) != 1 {
			return ""
		}
		return out[0]["lifecycleState"].(string)
	}

	require.Eventually(t, func() bool {
		resourceEvent("evt.resource.order.completed", order1)
		resourceEvent("evt.resource.order.completed", order2)
		return stateOf(order1) == "reserved" && stateOf(order2) == "reserved"
	}, 30*time.Second, 500*time.Millisecond)

	// Item 1 passes: its resources go in service, the other item's stay reserved.
	require.Eventually(t, func() bool {
		activation(ext[order1], "completed")
		return stateOf(order1) == "inService"
	}, 30*time.Second, 500*time.Millisecond, "the activation did not put the resources in service")
	activation(ext[order1], "completed")
	activation(soID+":9", "completed")
	time.Sleep(2 * time.Second)
	assert.Equal(t, "inService", stateOf(order1), "a redelivery changes nothing")
	assert.Equal(t, "reserved", stateOf(order2))

	// A failed activation is not consumed: nothing moves; the cancellation that follows it
	// retires, whatever the state.
	activation(ext[order2], "failed")
	time.Sleep(time.Second)
	assert.Equal(t, "reserved", stateOf(order2))
	resourceEvent("evt.resource.order.cancelled", order2)
	resourceEvent("evt.resource.order.cancelled", order1)
	require.Eventually(t, func() bool { return stateOf(order1) == "retired" && stateOf(order2) == "retired" }, 30*time.Second, 200*time.Millisecond)
	activation(ext[order2], "completed")
	time.Sleep(time.Second)
	assert.Equal(t, "retired", stateOf(order2), "a retired resource is not revived by a late activation")

	// The activation overtakes the completion of its resource order.
	activation(ext[order3], "completed")
	time.Sleep(time.Second)
	require.Eventually(t, func() bool {
		resourceEvent("evt.resource.order.completed", order3)
		return stateOf(order3) == "inService"
	}, 30*time.Second, 500*time.Millisecond, "the late completion must record the resources in service")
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
			return consumerCount(conn, "q.resource.inventory") == 1 && consumerCount(conn, "q.resource.inventory.activation") == 1
		}, 60*time.Second, 200*time.Millisecond, "both resource inventory queues must have a consumer")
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
