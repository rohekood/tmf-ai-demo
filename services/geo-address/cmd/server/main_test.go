package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/rabbitmq"

	"tmf/pkg/health"
	"tmf/pkg/porttest"
	prabbit "tmf/pkg/rabbitmq"
	"tmf/services/geo-address/internal/adapter/peerguard"
	"tmf/services/geo-address/internal/core/domain"
)

var testRabbitURL string

func TestMain(m *testing.M) { os.Exit(runTests(m)) }

// runTests starts the broker and runs the tests; the container is terminated by a defer.
func runTests(m *testing.M) int {
	ctx := context.Background()
	rmq, err := rabbitmq.Run(ctx, "rabbitmq:3.12-management-alpine",
		testcontainers.WithEnv(map[string]string{"RABBITMQ_DEFAULT_USER": "admin", "RABBITMQ_DEFAULT_PASS": "admin"}))
	defer func() {
		if rmq != nil {
			_ = rmq.Terminate(ctx)
		}
	}()
	if err != nil {
		log.Printf("Failed to start rabbitmq container: %v", err)
		return 1
	}
	url, err := rmq.AmqpURL(ctx)
	if err != nil {
		log.Printf("Failed to get rabbitmq AMQP URL: %v", err)
		return 1
	}
	testRabbitURL = strings.Replace(url, "guest:guest", "admin:admin", 1)

	defaultPort = porttest.Sentinel
	listen = kernelAssignedPort(listen)
	return m.Run()
}

// kernelAssignedPort wraps the bind so the address ":"+porttest.Sentinel binds port 0.
func kernelAssignedPort(l func(string, http.Handler) (*health.Server, error)) func(string, http.Handler) (*health.Server, error) {
	return func(addr string, h http.Handler) (*health.Server, error) { return l(porttest.Rewrite(addr), h) }
}

// boundPort makes the next run report the port its server bound.
func boundPort(t *testing.T) func() string {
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
	return func() string { t.Helper(); return bound.Wait(t, "http server") }
}

func testEnv(extra map[string]string) func(string) string {
	return func(k string) string {
		if v, ok := extra[k]; ok {
			return v
		}
		switch k {
		case "RABBITMQ_URL":
			return testRabbitURL
		case "HTTP_PORT":
			return porttest.Sentinel
		}
		return ""
	}
}

func status(port, path string) int {
	resp, err := http.Get("http://127.0.0.1:" + port + path)
	if err != nil {
		return 0
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func waitStatus(t *testing.T, port, path string, want int) {
	t.Helper()
	require.Eventually(t, func() bool { return status(port, path) == want }, 60*time.Second, 10*time.Millisecond,
		"GET %s never answered %d", path, want)
}

func TestRun_RejectsAnInvalidPort(t *testing.T) {
	err := run(context.Background(), testEnv(map[string]string{"HTTP_PORT": "0"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid HTTP_PORT")
}

func TestRun_PublisherFails(t *testing.T) {
	orig := newPublisher
	newPublisher = func(string) (prabbit.Publisher, error) { return nil, errors.New("no publisher") }
	defer func() { newPublisher = orig }()

	err := run(context.Background(), testEnv(nil))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create publisher")
}

func TestRun_DefaultsTheBrokerURL(t *testing.T) {
	var got string
	orig := newPublisher
	newPublisher = func(url string) (prabbit.Publisher, error) { got = url; return nil, errors.New("stop here") }
	defer func() { newPublisher = orig }()

	require.Error(t, run(context.Background(), func(k string) string {
		if k == "HTTP_PORT" {
			return porttest.Sentinel
		}
		return ""
	}))
	assert.Equal(t, "amqp://guest:guest@localhost:5672/", got)
}

func TestRun_RabbitDialFails(t *testing.T) {
	orig := dialRabbit
	dialRabbit = func(string) (*amqp.Connection, error) { return nil, errors.New("broker down") }
	defer func() { dialRabbit = orig }()

	err := run(context.Background(), testEnv(nil))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to RabbitMQ")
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
		assert.Contains(t, err.Error(), "failed to create consumer q.geo.address.rpc")
	})
	t.Run("subscribe", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return fakeConsumer{err: errors.New("bind refused")}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), testEnv(nil))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to subscribe q.geo.address.rpc: failed to bind query.gis.geography.check")
	})
}

func TestRun_FailsWhenThePortIsTaken(t *testing.T) {
	port := boundPort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, testEnv(nil)) }()
	taken := port()

	err := run(context.Background(), testEnv(map[string]string{"HTTP_PORT": taken}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to start http server")
	cancel()
	require.NoError(t, <-done)
}

func post(t *testing.T, url, body string) map[string]any {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var out map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	return out
}

// TestRun_ServesTheAPIAndAnswersTheGeographyQuery drives the real wiring: REST validation and
// feasibility, the probes on the same port, and the geography query through the broker, with the
// default and a configured set of unserved cities.
func TestRun_ServesTheAPIAndAnswersTheGeographyQuery(t *testing.T) {
	port := boundPort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, testEnv(map[string]string{"GEO_UNSERVED_CITIES": "Atlantis, Nowhere"})) }()
	p := port()
	waitStatus(t, p, "/healthz", http.StatusOK)
	waitStatus(t, p, "/readyz", http.StatusOK)
	waitStatus(t, p, "/health", http.StatusOK)

	base := "http://127.0.0.1:" + p
	v := post(t, base+"/tmf-api/geographicAddressManagement/v4/geographicAddressValidation",
		`{"submittedGeographicAddress":{"streetName":"Main St","city":"Berlin"}}`)
	assert.Equal(t, "success", v["validationResult"])
	assert.NotEmpty(t, v["id"])

	c := post(t, base+"/tmf-api/serviceQualificationManagement/v4/checkServiceQualification",
		`{"serviceQualificationItem":[{"id":"1","service":{"place":[{"streetName":"Main St","city":"Atlantis"}]}}]}`)
	assert.Equal(t, "unqualified", c["serviceQualificationItem"].([]any)[0].(map[string]any)["qualificationResult"])

	client, err := prabbit.NewRPCClient(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	ask := func(city string) map[string]any {
		reqCtx, cancelReq := context.WithTimeout(ctx, 20*time.Second)
		defer cancelReq()
		raw, err := client.RequestToExchange(reqCtx, "ex.domain.market", "query.gis.geography.check",
			map[string]any{"address": map[string]any{"street": "Main St", "city": city}})
		require.NoError(t, err)
		var out map[string]any
		require.NoError(t, json.Unmarshal(raw, &out))
		return out
	}
	assert.Equal(t, true, ask("Berlin")["inFootprint"])
	assert.Equal(t, false, ask("Atlantis")["inFootprint"])

	cancel()
	require.NoError(t, <-done)
}

func TestRun_DefaultsToRefusingNowhere(t *testing.T) {
	port := boundPort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, testEnv(nil)) }()
	p := port()
	waitStatus(t, p, "/readyz", http.StatusOK)

	c := post(t, "http://127.0.0.1:"+p+"/tmf-api/serviceQualificationManagement/v4/checkServiceQualification",
		`{"serviceQualificationItem":[{"id":"1","service":{"place":[{"streetName":"Main St","city":"Nowhere"}]}}]}`)
	assert.Equal(t, "unqualified", c["serviceQualificationItem"].([]any)[0].(map[string]any)["qualificationResult"])

	cancel()
	require.NoError(t, <-done)
}

func TestNewID(t *testing.T) {
	a := newID()
	assert.Len(t, a, 32)
	assert.NotEqual(t, a, newID())
}

func TestMain_Signal(t *testing.T) {
	_ = os.Setenv("RABBITMQ_URL", testRabbitURL)
	t.Cleanup(func() { _ = os.Unsetenv("RABBITMQ_URL") })
	go func() {
		time.Sleep(500 * time.Millisecond)
		if p, err := os.FindProcess(os.Getpid()); err == nil {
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

// The production failure: the broker drops the service's connections while it runs. The service
// must keep answering afterwards: the consumer is rebuilt on the reconnected connection. Runs
// against a broker this test owns: close_all_connections drops every client connection on it.
func TestRun_AnswersAgainAfterBrokerConnectionLoss(t *testing.T) {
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
	port := boundPort(t)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(runCtx, testEnv(map[string]string{"RABBITMQ_URL": url})) }()
	p := port()
	waitStatus(t, p, "/readyz", http.StatusOK)

	code, _, err := rmq.Exec(ctx, []string{"rabbitmqctl", "close_all_connections", "test"})
	require.NoError(t, err)
	require.Equal(t, 0, code)

	// While the supervisor rebuilds the connection the service is not ready but stays alive.
	waitStatus(t, p, "/readyz", http.StatusServiceUnavailable)
	assert.Equal(t, http.StatusOK, status(p, "/healthz"))
	waitStatus(t, p, "/readyz", http.StatusOK)

	require.Eventually(t, func() bool {
		client, err := prabbit.NewRPCClient(url)
		if err != nil {
			return false
		}
		defer func() { _ = client.Close() }()
		reqCtx, cancelReq := context.WithTimeout(ctx, 3*time.Second)
		defer cancelReq()
		raw, err := client.RequestToExchange(reqCtx, "ex.domain.market", "query.gis.geography.check",
			map[string]any{"address": map[string]any{"street": "S", "city": "Berlin"}})
		return err == nil && strings.Contains(string(raw), `"inFootprint":true`)
	}, 60*time.Second, 200*time.Millisecond, "the query is not answered after the reconnect")

	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("run did not stop after the context was cancelled")
	}
}

func TestRun_RejectsAWeakIDKey(t *testing.T) {
	err := run(context.Background(), testEnv(map[string]string{"GEO_ADDRESS_ID_KEY": "short"}))
	assert.ErrorIs(t, err, domain.ErrWeakIDKey)
}

func TestNewIDCodec(t *testing.T) {
	var logs strings.Builder
	logger := slog.New(slog.NewTextHandler(&logs, nil))

	configured, err := newIDCodec("a-configured-secret-key", logger)
	require.NoError(t, err)
	again, err := newIDCodec("a-configured-secret-key", logger)
	require.NoError(t, err)
	a := domain.Address{Street: "Main St", City: "Berlin"}
	assert.Equal(t, configured.ID(a), again.ID(a), "a configured key gives the same ids in every process")
	assert.Empty(t, logs.String())

	ephemeral, err := newIDCodec("", logger)
	require.NoError(t, err)
	other, err := newIDCodec("", logger)
	require.NoError(t, err)
	assert.NotEqual(t, ephemeral.ID(a), other.ID(a), "without a key every process has its own")
	assert.Contains(t, logs.String(), "GEO_ADDRESS_ID_KEY is not set")
	assert.NotContains(t, logs.String(), ephemeral.ID(a))
}

// The address id is opaque end to end: validated through the real wiring, the id and the href
// carry no part of the address, and the same id retrieves it.
func TestRun_IssuesOpaqueAddressIDs(t *testing.T) {
	port := boundPort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, testEnv(map[string]string{"GEO_ADDRESS_ID_KEY": "an-integration-secret"})) }()
	p := port()
	waitStatus(t, p, "/readyz", http.StatusOK)

	base := "http://127.0.0.1:" + p + "/tmf-api/geographicAddressManagement/v4/"
	v := post(t, base+"geographicAddressValidation",
		`{"submittedGeographicAddress":{"streetName":"Confidential Allee","streetNr":"7741","city":"Berlin"}}`)
	valid := v["validGeographicAddress"].(map[string]any)
	href := valid["href"].(string)
	for _, leak := range []string{"Confidential", "7741", "Berlin"} {
		assert.NotContains(t, href, leak)
	}
	resp, err := http.Get("http://127.0.0.1:" + p + href)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	cancel()
	require.NoError(t, <-done)
}

// holdPeerQueue makes the test broker look as if mock-gis were running: a consumer on its queue.
// It lets go of the queue when the test ends.
func holdPeerQueue(t *testing.T) (release func()) {
	t.Helper()
	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	ch, err := conn.Channel()
	require.NoError(t, err)
	_, err = ch.QueueDeclare(peerQueue, false, false, false, false, nil)
	require.NoError(t, err)
	_, err = ch.Consume(peerQueue, "", true, false, false, false, nil)
	require.NoError(t, err)
	var once sync.Once
	release = func() { once.Do(func() { _ = conn.Close() }) }
	t.Cleanup(release)
	return release
}

// With mock-gis already consuming, the service refuses to start: it would answer every query
// next to it and the first reply would win.
func TestRun_RefusesToStartNextToMockGIS(t *testing.T) {
	holdPeerQueue(t)
	err := run(context.Background(), testEnv(nil))
	require.Error(t, err)
	assert.ErrorIs(t, err, peerguard.ErrPeerActive)
	assert.Contains(t, err.Error(), peerQueue)
}

// With mock-gis started after the service, the service stops itself instead of answering twice.
func TestRun_StopsWhenMockGISAppears(t *testing.T) {
	old := peerCheckInterval
	peerCheckInterval = 50 * time.Millisecond
	t.Cleanup(func() { peerCheckInterval = old })
	port := boundPort(t)
	done := make(chan error, 1)
	go func() { done <- run(context.Background(), testEnv(nil)) }()
	waitStatus(t, port(), "/readyz", http.StatusOK)

	holdPeerQueue(t)
	select {
	case err := <-done:
		assert.ErrorIs(t, err, peerguard.ErrPeerActive)
	case <-time.After(30 * time.Second):
		t.Fatal("the service kept running next to mock-gis")
	}
}

// If the startup check cannot reach the broker the service does not run unguarded: it fails and
// is restarted. Here the connection is closed under the service before the first check.
func TestRun_FailsWhenThePeerCannotBeChecked(t *testing.T) {
	orig := newConsumerFunc
	newConsumerFunc = func(conn *amqp.Connection, _, _ string, _ ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
		_ = conn.Close()
		return fakeConsumer{}, nil
	}
	defer func() { newConsumerFunc = orig }()

	err := run(context.Background(), testEnv(nil))
	require.Error(t, err)
	assert.NotErrorIs(t, err, peerguard.ErrPeerActive)
	assert.Contains(t, err.Error(), "failed to open channel")
}

// docker-compose.yml gives geo-address a fixed, dev-only key, so ids survive restarts of the
// default dev stack. The default must be accepted by the service (at least MinIDKeyLen bytes),
// must be labelled as dev-only, and an id issued before a restart (a new codec from the same
// key) must still resolve.
func TestComposeDefaultIDKey(t *testing.T) {
	raw, err := os.ReadFile("../../../../docker-compose.yml")
	require.NoError(t, err)
	compose := string(raw)

	m := regexp.MustCompile(`GEO_ADDRESS_ID_KEY=\$\{GEO_ADDRESS_ID_KEY:-([^}]+)\}`).FindStringSubmatch(compose)
	require.NotNil(t, m, "docker-compose.yml must give GEO_ADDRESS_ID_KEY a default")
	key := m[1]
	assert.GreaterOrEqual(t, len(key), domain.MinIDKeyLen)
	assert.Contains(t, strings.ToLower(key), "dev-only", "the key literal says it is dev-only")
	assert.Contains(t, compose, "development only, never use outside compose")

	logger := slog.New(slog.NewTextHandler(&strings.Builder{}, nil))
	before, err := newIDCodec(key, logger)
	require.NoError(t, err, "the service accepts the compose default")
	a := domain.Address{Street: "Main St", City: "Berlin"}
	id := before.ID(a)
	after, err := newIDCodec(key, logger) // the restarted process
	require.NoError(t, err)
	got, err := after.Decode(id)
	require.NoError(t, err)
	assert.Equal(t, a, got)
}
