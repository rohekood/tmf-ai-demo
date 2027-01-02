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
	// testIssuer is the token issuer the service under test trusts, started by TestMain.
	testIssuer *apiauthtest.Issuer
)

// allScopes are the scopes of the API; operatorToken holds all of them.
var allScopes = []string{"serviceactivation:read:any", "servicetest:read:any"}

// token mints a token of sub with the scopes given.
func token(sub string, scopes ...string) string {
	return testIssuer.Token(apiauthtest.Claims{Sub: sub, Scopes: scopes})
}

func operatorToken() string { return token("test-operator", allScopes...) }

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

// runTests starts the containers and runs the tests. The containers are terminated by defers,
// so one that already started is cleaned up even when the other fails to start.
func runTests(m *testing.M) int {
	var stopIssuer func()
	testIssuer, stopIssuer = apiauthtest.Start()
	defer stopIssuer()

	ctx := context.Background()

	pgContainer, err := postgres.Run(ctx,
		"postgres:15",
		postgres.WithDatabase("activation_db"),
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

	err := run(context.Background(), envWith(map[string]string{"DB_URL": newDatabase(t, "activation_dial")}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to RabbitMQ")
}

func TestRun_FailsWhenTheHTTPPortIsTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)

	err = run(context.Background(), envWith(map[string]string{"HTTP_PORT": port, "DB_URL": newDatabase(t, "activation_port")}))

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
	return strings.Replace(testDBURL, "/activation_db?", "/"+name+"?", 1)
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
		return envWith(map[string]string{"DB_URL": newDatabase(t, "activation_consumer")})
	}
	t.Run("create consumer", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return nil, errors.New("channel refused")
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.service.activation")
	})

	t.Run("subscribe the deactivation", func(t *testing.T) {
		calls, failOn := 0, 2
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return fakeConsumer{calls: &calls, failOn: &failOn}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to subscribe q.service.activation to cmd.service.deactivation.create")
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
		assert.Contains(t, err.Error(), "failed to subscribe q.service.activation to cmd.service.activation.create")
	})
}

func TestRun_ServesProbesAndShutsDown(t *testing.T) {
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"HTTP_PORT": testProbePort, "DB_URL": newDatabase(t, "activation_probe")}))
	}()
	port := probePort()

	waitProbe(t, port, "/healthz", http.StatusOK)
	waitProbe(t, port, "/readyz", http.StatusOK)
	cancel()
	require.NoError(t, <-done)
}

func TestMain_RunsUntilSignalled(t *testing.T) {
	t.Setenv("DB_URL", newDatabase(t, "activation_main"))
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

func TestRun_InvalidOutboxRetention(t *testing.T) {
	err := run(context.Background(), envWith(map[string]string{"SERVICE_ACTIVATION_OUTBOX_RETENTION": "soon"}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "SERVICE_ACTIVATION_OUTBOX_RETENTION")
}

func TestRun_PublisherFails(t *testing.T) {
	orig := newPublisher
	newPublisher = func(string) (prabbit.Publisher, error) { return nil, errors.New("broker refused") }
	defer func() { newPublisher = orig }()

	err := run(context.Background(), envWith(map[string]string{"DB_URL": newDatabase(t, "activation_publisher")}))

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
		done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "activation_pruner"), "HTTP_PORT": testProbePort}))
	}()

	select {
	case <-ran:
	case <-time.After(60 * time.Second):
		t.Fatal("the pruner did not start")
	}
	cancel()
	require.NoError(t, <-done)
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
			"DB_URL": newDatabase(t, "activation_loss"), "RABBITMQ_URL": url, "HTTP_PORT": testProbePort,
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
		q, err := ch.QueueDeclarePassive("q.service.activation", true, false, false, false, nil)
		if err != nil {
			return -1
		}
		_ = ch.Close()
		return q.Consumers
	}
	waitConsumers := func() {
		t.Helper()
		require.Eventually(t, func() bool { return consumers() == 1 }, 60*time.Second, 200*time.Millisecond,
			"the activation queue must have a consumer")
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

// TestRun_EndToEnd drives the real wiring through the broker, with the mock NMS configured to
// refuse the configuration of an external id containing "refuse" and to fail the test of one
// containing "flaky": a command that passes completes and announces evt.service.activation.completed,
// one the network refuses and one whose test fails announce evt.service.activation.failed with the
// reason, a duplicate command announces nothing, and the monitor and the service test are readable
// over REST. A command that is not JSON or invalid is dead-lettered.
func TestRun_EndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "activation_e2e")
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{
			"DB_URL": dbURL, "HTTP_PORT": testProbePort,
			"SERVICE_ACTIVATION_MOCK_FAIL_APPLY": "refuse", "SERVICE_ACTIVATION_MOCK_FAIL_TEST": "flaky",
		}))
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
		return ch.ExchangeDeclarePassive("ex.domain.service", "topic", true, false, false, false, nil) == nil
	}, 30*time.Second, 100*time.Millisecond, "the exchange must exist once the service runs")
	evq, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(evq.Name, "evt.service.activation.#", "ex.domain.service", false, nil))
	events, err := ch.Consume(evq.Name, "", true, true, false, false, nil)
	require.NoError(t, err)

	type result struct {
		key string
		a   map[string]any
	}
	next := func() result {
		t.Helper()
		select {
		case d := <-events:
			var body struct {
				ServiceActivation map[string]any `json:"serviceActivation"`
			}
			require.NoError(t, json.Unmarshal(d.Body, &body))
			return result{d.RoutingKey, body.ServiceActivation}
		case <-time.After(30 * time.Second):
			t.Fatal("no event within 30s")
			return result{}
		}
	}
	command := func(externalID string) {
		t.Helper()
		body, err := json.Marshal(map[string]any{
			"externalId": externalID, "serviceOrderId": "so-" + externalID, "itemId": "1.1", "sagaId": "saga-1",
			"serviceSpecification":  map[string]any{"id": "RFS_GPON", "@referredType": "ResourceFacingServiceSpecification"},
			"serviceCharacteristic": []map[string]any{{"name": "vlan", "value": "100"}},
		})
		require.NoError(t, err)
		require.NoError(t, ch.PublishWithContext(context.Background(), "ex.domain.service", "cmd.service.activation.create", false, false,
			amqp.Publishing{ContentType: "application/json", Body: body}))
	}
	getJSON := func(path string, out any) {
		t.Helper()
		resp, err := get(base+path, operatorToken())
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.NoError(t, json.NewDecoder(resp.Body).Decode(out))
	}

	// The consumer binds its queue asynchronously: the first command is republished until it is
	// answered (it is idempotent per external id, so the repeats change and announce nothing).
	okID := "ok-" + uuid.NewString()
	var res result
	require.Eventually(t, func() bool {
		command(okID)
		select {
		case d := <-events:
			var body struct {
				ServiceActivation map[string]any `json:"serviceActivation"`
			}
			require.NoError(t, json.Unmarshal(d.Body, &body))
			res = result{d.RoutingKey, body.ServiceActivation}
			return true
		case <-time.After(500 * time.Millisecond):
			return false
		}
	}, 30*time.Second, 10*time.Millisecond, "the command was not answered")
	assert.Equal(t, "evt.service.activation.completed", res.key)
	assert.Equal(t, "completed", res.a["state"])
	assert.Equal(t, okID, res.a["externalId"])
	assert.Equal(t, "mock-nms:"+okID, res.a["configurationRef"])
	assert.Equal(t, "passed", res.a["serviceTest"].(map[string]any)["result"])

	refusedID := "refuse-" + uuid.NewString()
	command(refusedID)
	res = next()
	assert.Equal(t, "evt.service.activation.failed", res.key)
	assert.Equal(t, refusedID, res.a["externalId"], "the duplicate of the first command announced nothing: this is the next event")
	assert.Contains(t, res.a["reason"], "activation rejected by the network")
	assert.NotContains(t, res.a, "serviceTest", "a refused configuration was not tested")

	flakyID := "flaky-" + uuid.NewString()
	command(flakyID)
	res = next()
	assert.Equal(t, "evt.service.activation.failed", res.key)
	assert.Equal(t, flakyID, res.a["externalId"])
	assert.Contains(t, res.a["reason"], "post-activation test failed")
	assert.Equal(t, true, res.a["rolledBack"])
	assert.Equal(t, "failed", res.a["serviceTest"].(map[string]any)["result"])

	// The read API: the monitors, the service test of the failed one, and the filters.
	var monitors []map[string]any
	getJSON("/tmf-api/serviceActivationAndConfiguration/v4/monitor", &monitors)
	assert.Len(t, monitors, 3)
	getJSON("/tmf-api/serviceActivationAndConfiguration/v4/monitor?state=failed", &monitors)
	assert.Len(t, monitors, 2)
	var tests []map[string]any
	getJSON("/tmf-api/serviceTest/v1/serviceTest?serviceOrderId=so-"+flakyID, &tests)
	require.Len(t, tests, 1)
	assert.Equal(t, "terminatedWithError", tests[0]["state"])

	// Commands that can never be processed are dead-lettered, and nothing is announced for them.
	for _, body := range []string{`not json`, `{"externalId":"x"}`} {
		require.NoError(t, ch.PublishWithContext(context.Background(), "ex.domain.service", "cmd.service.activation.create", false, false,
			amqp.Publishing{ContentType: "application/json", Body: []byte(body)}))
	}
	require.Eventually(t, func() bool {
		q, err := ch.QueueDeclarePassive("q.service.activation.dlq", true, false, false, false, nil)
		return err == nil && q.Messages == 2
	}, 30*time.Second, 50*time.Millisecond)
	select {
	case d := <-events:
		t.Fatalf("unexpected event %s", d.RoutingKey)
	case <-time.After(300 * time.Millisecond):
	}
}

// TestRun_DeactivatesAnActivatedServiceEndToEnd: a service is activated, then
// cmd.service.deactivation.create takes its configuration back and evt.service.deactivation.completed
// is published; the mock NMS refuses one configuration, which is a failed deactivation, and a
// deactivation of an activation that does not exist is failed too.
func TestRun_DeactivatesAnActivatedServiceEndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "activation_deactivate")
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{
			"DB_URL": dbURL, "HTTP_PORT": testProbePort, "SERVICE_ACTIVATION_MOCK_FAIL_ROLLBACK": "stuck",
		}))
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	probePort()

	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()
	require.Eventually(t, func() bool {
		return ch.ExchangeDeclarePassive("ex.domain.service", "topic", true, false, false, false, nil) == nil
	}, 30*time.Second, 100*time.Millisecond)
	evq, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(evq.Name, "evt.service.#", "ex.domain.service", false, nil))
	events, err := ch.Consume(evq.Name, "", true, true, false, false, nil)
	require.NoError(t, err)

	send := func(key string, body map[string]any) {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		require.NoError(t, ch.PublishWithContext(context.Background(), "ex.domain.service", key, false, false,
			amqp.Publishing{ContentType: "application/json", Body: raw}))
	}
	activate := func(externalID string) {
		send("cmd.service.activation.create", map[string]any{
			"externalId": externalID, "serviceOrderId": "so", "itemId": externalID, "serviceSpecification": map[string]any{"id": "RFS_GPON"}})
	}
	deactivate := func(externalID, activationID string) {
		send("cmd.service.deactivation.create", map[string]any{
			"externalId": externalID, "serviceOrderId": "term", "itemId": externalID, "activationExternalId": activationID,
			"serviceSpecification": map[string]any{"id": "RFS_GPON"}})
	}
	next := func() (string, map[string]any) {
		t.Helper()
		select {
		case d := <-events:
			var body map[string]map[string]any
			require.NoError(t, json.Unmarshal(d.Body, &body))
			for _, v := range body {
				return d.RoutingKey, v
			}
		case <-time.After(30 * time.Second):
			t.Fatal("no event within 30s")
		}
		return "", nil
	}

	okID, stuckID := "ok-"+uuid.NewString(), "stuck-"+uuid.NewString()
	// The consumer binds its queue asynchronously: the first command is republished until answered.
	require.Eventually(t, func() bool {
		activate(okID)
		select {
		case <-events:
			return true
		case <-time.After(500 * time.Millisecond):
			return false
		}
	}, 30*time.Second, 10*time.Millisecond)
	activate(stuckID)
	key, _ := next()
	require.Equal(t, "evt.service.activation.completed", key)

	deactivate("d-"+okID, okID)
	key, evt := next()
	assert.Equal(t, "evt.service.deactivation.completed", key)
	assert.Equal(t, "d-"+okID, evt["externalId"])
	assert.Equal(t, "mock-nms:"+okID, evt["configurationRef"])

	deactivate("d-"+stuckID, stuckID)
	key, evt = next()
	assert.Equal(t, "evt.service.deactivation.failed", key)
	assert.Contains(t, evt["reason"], "deactivation rejected by the network")

	deactivate("d-nothing", "nothing")
	key, evt = next()
	assert.Equal(t, "evt.service.deactivation.failed", key)
	assert.Equal(t, "no activation nothing to take down", evt["reason"])
}

// get reads url with the bearer token tok (none when empty).
func get(url, tok string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	return http.DefaultClient.Do(req)
}
