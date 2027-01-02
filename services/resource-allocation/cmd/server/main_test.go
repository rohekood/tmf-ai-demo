package main

import (
	"bytes"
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

// allScopes are the scopes of the API; operatorToken holds all of them.
var allScopes = []string{
	"resourceorder:read:any", "resourceorder:create:any", "resourceorder:cancel:any",
	"resourcespecification:read:any", "resourcepool:read:any", "resourcepool:manage:any",
}

// token mints a token of sub with the scopes given.
func token(sub string, scopes ...string) string {
	return testIssuer.Token(apiauthtest.Claims{Sub: sub, Scopes: scopes})
}

func operatorToken() string { return token("test-operator", allScopes...) }

// operatorTransport sends the operator's token on every request that carries no Authorization
// header, so the tests that drive the API through http.DefaultClient (http.Get, http.Post) need no
// header of their own. A test of the refusals uses a client without it (anonymousClient).
type operatorTransport struct{ next http.RoundTripper }

func (o operatorTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("Authorization") == "" {
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", "Bearer "+operatorToken())
	}
	return o.next.RoundTrip(r)
}

var anonymousClient = &http.Client{Transport: &http.Transport{}}

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

// runTests starts the containers and runs the tests. The containers are terminated by defers,
// so one that already started is cleaned up even when the other fails to start.
func runTests(m *testing.M) int {
	var stopIssuer func()
	testIssuer, stopIssuer = apiauthtest.Start()
	defer stopIssuer()
	http.DefaultClient.Transport = operatorTransport{next: http.DefaultTransport}

	ctx := context.Background()

	pgContainer, err := postgres.Run(ctx,
		"postgres:15",
		postgres.WithDatabase("allocation_db"),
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
	case "RESOURCE_STANDIN_SEED_POOLS":
		// The migrations seed no pool: the tests want the fixture stock the service used to have.
		return "true"
	case "AUTH_ISSUER_URL":
		return testIssuer.URL
	case "AUTH_AUDIENCE":
		return apiauthtest.Audience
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

	err := run(context.Background(), envWith(map[string]string{"DB_URL": newDatabase(t, "allocation_dial")}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to RabbitMQ")
}

func TestRun_FailsWhenTheHTTPPortIsTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)

	err = run(context.Background(), envWith(map[string]string{"HTTP_PORT": port, "DB_URL": newDatabase(t, "allocation_port")}))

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
	return strings.Replace(testDBURL, "/allocation_db?", "/"+name+"?", 1)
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
		return envWith(map[string]string{"DB_URL": newDatabase(t, "allocation_consumer")})
	}
	t.Run("create consumer", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return nil, errors.New("channel refused")
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.resource.allocation")
	})

	t.Run("create checkout consumer", func(t *testing.T) {
		orig, calls := newConsumerFunc, 0
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			calls++
			if calls == 2 {
				return nil, errors.New("channel refused")
			}
			return fakeConsumer{calls: new(int), failOn: new(int)}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.resource.checkout")
	})

	t.Run("create capacity consumer", func(t *testing.T) {
		orig, calls := newConsumerFunc, 0
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			calls++
			if calls == 3 {
				return nil, errors.New("channel refused")
			}
			return fakeConsumer{calls: new(int), failOn: new(int)}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.resource.capacity")
	})

	t.Run("subscribe the capacity query", func(t *testing.T) {
		calls, failOn := 0, 5
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return fakeConsumer{calls: &calls, failOn: &failOn}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to subscribe q.resource.capacity to query.inventory.resource.capacity")
	})

	// The allocation consumer subscribes twice (calls 1, 2), the checkout consumer twice (3, 4),
	// the capacity consumer once (5).
	for failOn, key := range map[int]string{1: "cmd.resource.order.create", 2: "cmd.resource.order.cancel"} {
		t.Run("subscribe "+key, func(t *testing.T) {
			calls, failOn := 0, failOn
			orig := newConsumerFunc
			newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
				return fakeConsumer{calls: &calls, failOn: &failOn}, nil
			}
			defer func() { newConsumerFunc = orig }()

			err := run(context.Background(), env(t))

			require.Error(t, err)
			assert.Contains(t, err.Error(), "failed to subscribe q.resource.allocation to "+key)
		})
	}
	for failOn, key := range map[int]string{3: "cmd.inventory.resource.reserve", 4: "cmd.inventory.resource.release"} {
		t.Run("subscribe "+key, func(t *testing.T) {
			calls, failOn := 0, failOn
			orig := newConsumerFunc
			newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
				return fakeConsumer{calls: &calls, failOn: &failOn}, nil
			}
			defer func() { newConsumerFunc = orig }()

			err := run(context.Background(), env(t))

			require.Error(t, err)
			assert.Contains(t, err.Error(), "failed to subscribe q.resource.checkout to "+key)
		})
	}
}

func TestRun_ServesProbesAndShutsDown(t *testing.T) {
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"HTTP_PORT": testProbePort, "DB_URL": newDatabase(t, "allocation_probe")}))
	}()
	port := probePort()

	waitProbe(t, port, "/healthz", http.StatusOK)
	waitProbe(t, port, "/readyz", http.StatusOK)
	cancel()
	require.NoError(t, <-done)
}

func TestMain_RunsUntilSignalled(t *testing.T) {
	t.Setenv("DB_URL", newDatabase(t, "allocation_main"))
	t.Setenv("RABBITMQ_URL", testRabbitURL)
	t.Setenv("HTTP_PORT", testProbePort)
	t.Setenv("AUTH_ISSUER_URL", testIssuer.URL)
	t.Setenv("AUTH_AUDIENCE", apiauthtest.Audience)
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

// TestRun_EndToEnd drives the real wiring through the broker: a create command allocates, a second
// order for the same pool item gets the next free one, a duplicate command changes nothing, an
// order the pool cannot serve fails with an event, a cancellation releases the resources (and the
// next order takes the released one again), and the answers are events on ex.domain.resource.
func TestRun_EndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "allocation_e2e")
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

	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()
	// The consumer's queue is declared with the consumer; the events are collected on a queue of
	// the test's own bound to the exchange the relay publishes to.
	require.Eventually(t, func() bool {
		return ch.ExchangeDeclarePassive("ex.domain.resource", "topic", true, false, false, false, nil) == nil
	}, 30*time.Second, 100*time.Millisecond, "the exchange must exist once the service runs")
	evq, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(evq.Name, "evt.resource.order.#", "ex.domain.resource", false, nil))
	events, err := ch.Consume(evq.Name, "", true, true, false, false, nil)
	require.NoError(t, err)
	nextEvent := func() (string, map[string]any) {
		t.Helper()
		select {
		case d := <-events:
			var body struct {
				ResourceOrder map[string]any `json:"resourceOrder"`
			}
			require.NoError(t, json.Unmarshal(d.Body, &body))
			return d.RoutingKey, body.ResourceOrder
		case <-time.After(30 * time.Second):
			t.Fatal("no event within 30s")
			return "", nil
		}
	}
	command := func(key string, payload map[string]any) {
		t.Helper()
		body, err := json.Marshal(payload)
		require.NoError(t, err)
		require.NoError(t, ch.PublishWithContext(context.Background(), "ex.domain.resource", key, false, false,
			amqp.Publishing{ContentType: "application/json", Body: body}))
	}
	getJSON := func(path string, out any) {
		t.Helper()
		resp, err := http.Get(base + path)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.NoError(t, json.NewDecoder(resp.Body).Decode(out))
	}
	order := func(external string, specs ...string) map[string]any {
		items := []map[string]any{}
		for i, sp := range specs {
			items = append(items, map[string]any{"id": fmt.Sprint(i + 1), "action": "add",
				"resource": map[string]any{"resourceSpecification": map[string]any{"id": sp}}})
		}
		return map[string]any{"externalId": external, "orderItem": items}
	}
	names := func(o map[string]any) []string {
		var out []string
		for _, it := range o["orderItem"].([]any) {
			out = append(out, it.(map[string]any)["resource"].(map[string]any)["name"].(string))
		}
		return out
	}
	extA, extB, extC := "rfs-"+uuid.NewString(), "rfs-"+uuid.NewString(), "rfs-"+uuid.NewString()

	// The queue is bound by the consumer asynchronously, so the first command is republished until
	// it is answered (the order is idempotent per external id: the repeats allocate nothing).
	var key string
	var got map[string]any
	require.Eventually(t, func() bool {
		command("cmd.resource.order.create", order(extA, "RS_PORT", "RS_VLAN", "RS_ONT"))
		select {
		case d := <-events:
			var body struct {
				ResourceOrder map[string]any `json:"resourceOrder"`
			}
			require.NoError(t, json.Unmarshal(d.Body, &body))
			key, got = d.RoutingKey, body.ResourceOrder
			return true
		case <-time.After(500 * time.Millisecond):
			return false
		}
	}, 30*time.Second, 10*time.Millisecond, "the create command was not answered")
	assert.Equal(t, "evt.resource.order.completed", key)
	assert.Equal(t, []string{"OLT-01/1/1", "100", "ONT-0001"}, names(got))

	command("cmd.resource.order.create", order(extB, "RS_PORT", "RS_VLAN"))
	key, got = nextEvent()
	assert.Equal(t, "evt.resource.order.completed", key)
	assert.Equal(t, []string{"OLT-01/1/2", "101"}, names(got), "the next free resources")
	orderB := got["id"].(string)

	// Nine VLANs cannot be served from a pool of eight: the order fails and holds nothing.
	command("cmd.resource.order.create", order(extC, "RS_VLAN", "RS_VLAN", "RS_VLAN", "RS_VLAN", "RS_VLAN", "RS_VLAN", "RS_VLAN", "RS_VLAN", "RS_VLAN"))
	key, got = nextEvent()
	assert.Equal(t, "evt.resource.order.failed", key)
	assert.Equal(t, "failed", got["state"])
	var pool map[string]any
	getJSON("/tmf-api/resourcePoolManagement/v1/pool/RS_VLAN", &pool)
	assert.Equal(t, map[string]any{"total": float64(8), "allocated": float64(2), "available": float64(6), "retired": float64(0), "low": false}, pool["capacity"])

	// A duplicate command and one of another type change nothing and answer nothing.
	command("cmd.resource.order.create", order(extB, "RS_PORT", "RS_VLAN"))
	command("cmd.resource.order.cancel", map[string]any{"resourceOrder": map[string]any{"externalId": "nobody"}})
	command("cmd.resource.order.cancel", map[string]any{"resourceOrder": map[string]any{"id": orderB}, "cancellationReason": "customer cancelled"})
	key, got = nextEvent()
	assert.Equal(t, "evt.resource.order.cancelled", key, "the duplicate and the unknown cancellation were silent")
	assert.Equal(t, orderB, got["id"])

	// B's port and VLAN are free again and the next order takes them.
	command("cmd.resource.order.create", order("rfs-"+uuid.NewString(), "RS_PORT", "RS_VLAN"))
	key, got = nextEvent()
	assert.Equal(t, "evt.resource.order.completed", key)
	assert.Equal(t, []string{"OLT-01/1/2", "101"}, names(got), "released resources are allocated again")

	var stored []map[string]any
	getJSON("/tmf-api/resourceOrderingManagement/v4/resourceOrder?externalId="+extB, &stored)
	require.Len(t, stored, 1)
	assert.Equal(t, "cancelled", stored[0]["state"])

	// Pool administration over REST: a retired ONT is never handed out by a command.
	postJSON := func(path, body string, want int, out any) {
		t.Helper()
		resp, err := http.Post(base+path, "application/json", strings.NewReader(body))
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, want, resp.StatusCode)
		if out != nil {
			require.NoError(t, json.NewDecoder(resp.Body).Decode(out))
		}
	}
	var ont map[string]any
	postJSON("/tmf-api/resourcePoolManagement/v1/pool/RS_ONT/resource", `{"name":"ONT-0009"}`, http.StatusCreated, &ont)
	postJSON("/tmf-api/resourcePoolManagement/v1/pool/RS_ONT/resource", `{"name":"ONT-0009"}`, http.StatusConflict, nil)
	var free []map[string]any
	getJSON("/tmf-api/resourcePoolManagement/v1/pool/RS_ONT/resource?state=free&limit=100", &free)
	require.Len(t, free, 8, "seven seeded and the added one (ONT-0001 is held by the first order)")
	postJSON("/tmf-api/resourcePoolManagement/v1/pool/RS_ONT/resource/"+free[0]["id"].(string)+"/retire", "", http.StatusOK, nil)
	retiredName := free[0]["name"].(string)
	for i := 0; i < 7; i++ {
		command("cmd.resource.order.create", order("rfs-"+uuid.NewString(), "RS_ONT"))
		key, got = nextEvent()
		assert.Equal(t, "evt.resource.order.completed", key)
		assert.NotEqual(t, []string{retiredName}, names(got))
	}
	command("cmd.resource.order.create", order("rfs-"+uuid.NewString(), "RS_ONT"))
	key, _ = nextEvent()
	assert.Equal(t, "evt.resource.order.failed", key, "the retired ONT is not handed out as the eighth")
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
	require.NoError(t, awaitBroker(url, brokerReadyTimeout), "rabbitmq container started but the broker is not ready")

	oldDelay := rabbitRetryDelay
	rabbitRetryDelay = 750 * time.Millisecond
	t.Cleanup(func() { rabbitRetryDelay = oldDelay })
	probePort := boundProbePort(t)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(runCtx, envWith(map[string]string{
			"DB_URL": newDatabase(t, "allocation_loss"), "RABBITMQ_URL": url, "HTTP_PORT": testProbePort,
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
		q, err := ch.QueueDeclarePassive("q.resource.allocation", true, false, false, false, nil)
		if err != nil {
			return -1
		}
		_ = ch.Close()
		return q.Consumers
	}
	waitConsumers := func() {
		t.Helper()
		require.Eventually(t, func() bool { return consumers() == 1 }, 60*time.Second, 200*time.Millisecond,
			"the allocation queue must have a consumer")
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

func TestRun_InvalidOutboxRetention(t *testing.T) {
	err := run(context.Background(), envWith(map[string]string{"RESOURCE_ALLOCATION_OUTBOX_RETENTION": "soon"}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "RESOURCE_ALLOCATION_OUTBOX_RETENTION")
}

func TestRun_PublisherFails(t *testing.T) {
	orig := newPublisher
	newPublisher = func(string) (prabbit.Publisher, error) { return nil, errors.New("broker refused") }
	defer func() { newPublisher = orig }()

	err := run(context.Background(), envWith(map[string]string{"DB_URL": newDatabase(t, "allocation_publisher")}))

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
		done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "allocation_pruner"), "HTTP_PORT": testProbePort}))
	}()

	select {
	case <-ran:
	case <-time.After(60 * time.Second):
		t.Fatal("the pruner did not start")
	}
	cancel()
	require.NoError(t, <-done)
}

// The checkout saga's capacity hold through the real broker: a reserve is granted while every pool
// has a free resource, refused (with the exhausted pool named) once one is empty and granted again
// when stock is added, a release is confirmed, any number of times, and a malformed command is
// dead-lettered. The commands are republished until the first answer arrives (the consumer binds
// its queue asynchronously), and each step reads only the answers of its own saga id.
func TestRun_CheckoutCapacityHold(t *testing.T) {
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "allocation_checkout"), "HTTP_PORT": testProbePort}))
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
	require.Eventually(t, func() bool {
		return ch.ExchangeDeclarePassive("ex.domain.order", "topic", true, false, false, false, nil) == nil
	}, 30*time.Second, 100*time.Millisecond, "the exchange must exist once the service runs")
	answers, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(answers.Name, "evt.inventory.resource.#", "ex.domain.order", false, nil))
	deliveries, err := ch.Consume(answers.Name, "", true, true, false, false, nil)
	require.NoError(t, err)

	send := func(key, saga string) {
		t.Helper()
		body, err := json.Marshal(map[string]any{"sagaId": saga, "items": []any{}})
		require.NoError(t, err)
		require.NoError(t, ch.PublishWithContext(context.Background(), "ex.domain.order", key, false, false,
			amqp.Publishing{ContentType: "application/json", Body: body}))
	}
	// answer sends the command until the answer of its saga arrives and returns its key and body.
	answer := func(key, saga string) (string, map[string]any) {
		t.Helper()
		var gotKey string
		var got map[string]any
		require.Eventually(t, func() bool {
			send(key, saga)
			deadline := time.After(500 * time.Millisecond)
			for {
				select {
				case d := <-deliveries:
					var body map[string]any
					require.NoError(t, json.Unmarshal(d.Body, &body))
					if body["orderId"] == saga || body["sagaId"] == saga {
						gotKey, got = d.RoutingKey, body
						return true
					}
				case <-deadline:
					return false
				}
			}
		}, 30*time.Second, 10*time.Millisecond, "%s of %s was not answered", key, saga)
		return gotKey, got
	}

	saga1 := uuid.NewString()
	k, body := answer("cmd.inventory.resource.reserve", saga1)
	assert.Equal(t, "evt.inventory.resource.reserved", k)
	assert.Equal(t, saga1, body["orderId"])

	// Eight ONTs in one order empty the pool: the next reserve is refused and names it.
	orderBody := map[string]any{"externalId": "fill-" + uuid.NewString(), "orderItem": func() []map[string]any {
		items := []map[string]any{}
		for i := 0; i < 8; i++ {
			items = append(items, map[string]any{"id": fmt.Sprint(i + 1), "action": "add",
				"resource": map[string]any{"resourceSpecification": map[string]any{"id": "RS_ONT"}}})
		}
		return items
	}()}
	raw, err := json.Marshal(orderBody)
	require.NoError(t, err)
	resp, err := http.Post(base+"/tmf-api/resourceOrderingManagement/v4/resourceOrder", "application/json", bytes.NewReader(raw))
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	saga2 := uuid.NewString()
	k, body = answer("cmd.inventory.resource.reserve", saga2)
	assert.Equal(t, "evt.inventory.resource.failed", k)
	assert.Equal(t, saga2, body["orderId"])
	assert.Equal(t, "InsufficientCapacity", body["reason"])
	assert.Equal(t, []any{"RS_ONT"}, body["resourceSpecifications"])

	// The release of the refused saga, and a repeat of it, are confirmed.
	for i := 0; i < 2; i++ {
		k, body = answer("cmd.inventory.resource.release", saga2)
		assert.Equal(t, "evt.inventory.resource.released", k)
		assert.Equal(t, saga2, body["sagaId"])
	}

	// Stock added: the same command is granted again.
	resp, err = http.Post(base+"/tmf-api/resourcePoolManagement/v1/pool/RS_ONT/resource", "application/json", strings.NewReader(`{"name":"ONT-0100"}`))
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	k, _ = answer("cmd.inventory.resource.reserve", saga2)
	assert.Equal(t, "evt.inventory.resource.reserved", k)

	// A command naming no saga uuid is dead-lettered, not answered.
	require.NoError(t, ch.PublishWithContext(context.Background(), "ex.domain.order", "cmd.inventory.resource.reserve", false, false,
		amqp.Publishing{ContentType: "application/json", Body: []byte(`{"sagaId":"saga-1"}`)}))
	require.Eventually(t, func() bool {
		q, err := ch.QueueDeclarePassive("q.resource.checkout.dlq", true, false, false, false, nil)
		return err == nil && q.Messages == 1
	}, 30*time.Second, 50*time.Millisecond)
}

// Qualification's capacity query through the real broker, with the client qualification uses: the
// answer is the RS_PORT pool (8 seeded ports, whatever the location), fewer free once an order
// holds ports, zero free when the pool is drained, and zero for a resource type no pool serves.
// The query is asked until the first answer arrives (the consumer binds its queue asynchronously).
func TestRun_CapacityQueryIsAnsweredFromThePools(t *testing.T) {
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "allocation_capacity"), "HTTP_PORT": testProbePort}))
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	base := "http://127.0.0.1:" + probePort()

	rpc, err := prabbit.NewRPCClient(testRabbitURL, prabbit.WithExchange("ex.domain.market"), prabbit.WithReplyQueue(prabbit.DirectReplyToQueue))
	require.NoError(t, err)
	defer func() { _ = rpc.Close() }()

	ask := func(location, resourceType string) map[string]any {
		t.Helper()
		var got map[string]any
		require.Eventually(t, func() bool {
			reqCtx, stop := context.WithTimeout(context.Background(), 2*time.Second)
			defer stop()
			raw, err := rpc.Request(reqCtx, "query.inventory.resource.capacity",
				map[string]any{"locationId": location, "resourceType": resourceType, "requestId": uuid.NewString()})
			return err == nil && json.Unmarshal(raw, &got) == nil
		}, 30*time.Second, 50*time.Millisecond, "the capacity query was not answered")
		return got
	}

	assert.Equal(t, map[string]any{"total": 8.0, "used": 0.0, "reserved": 0.0, "free": 8.0}, ask("CABINET_BERLIN_05", "OLT_PORT"))
	assert.Equal(t, ask("CABINET_BERLIN_05", "OLT_PORT"), ask("CABINET_HAMBURG_01", "GPON_PORT"),
		"the pools have no location: every location and both port types read the same pool")

	order := func(externalID string, n int) {
		t.Helper()
		items := []map[string]any{}
		for i := 0; i < n; i++ {
			items = append(items, map[string]any{"id": fmt.Sprint(i + 1), "action": "add",
				"resource": map[string]any{"resourceSpecification": map[string]any{"id": "RS_PORT"}}})
		}
		raw, err := json.Marshal(map[string]any{"externalId": externalID, "orderItem": items})
		require.NoError(t, err)
		resp, err := http.Post(base+"/tmf-api/resourceOrderingManagement/v4/resourceOrder", "application/json", bytes.NewReader(raw))
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusCreated, resp.StatusCode)
	}
	order("hold-"+uuid.NewString(), 3)
	assert.Equal(t, map[string]any{"total": 8.0, "used": 3.0, "reserved": 0.0, "free": 5.0}, ask("CABINET_BERLIN_05", "OLT_PORT"))

	order("drain-"+uuid.NewString(), 5)
	assert.Equal(t, map[string]any{"total": 8.0, "used": 8.0, "reserved": 0.0, "free": 0.0}, ask("CABINET_BERLIN_05", "OLT_PORT"),
		"a drained pool answers no free port")
	assert.Equal(t, map[string]any{"total": 0.0, "used": 0.0, "reserved": 0.0, "free": 0.0}, ask("CABINET_BERLIN_05", "COPPER_PAIR"))
}
