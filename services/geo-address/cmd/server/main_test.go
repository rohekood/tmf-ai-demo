package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/modules/rabbitmq"
	"github.com/testcontainers/testcontainers-go/wait"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/health"
	"tmf/pkg/porttest"
	prabbit "tmf/pkg/rabbitmq"
	"tmf/services/geo-address/internal/adapter/peerguard"
	"tmf/services/geo-address/internal/adapter/repository"
	"tmf/services/geo-address/internal/core/domain"
)

var testRabbitURL, testDBURL string

func TestMain(m *testing.M) { os.Exit(runTests(m)) }

// runTests starts the broker and runs the tests; the container is terminated by a defer.
func runTests(m *testing.M) int {
	// The migrations are read from the working directory, the service's root, as in the image.
	if err := os.Chdir("../../"); err != nil {
		log.Printf("Failed to chdir: %v", err)
		return 1
	}
	ctx := context.Background()
	pg, err := postgres.Run(ctx, "postgres:15",
		postgres.WithDatabase("geo_address_db"), postgres.WithUsername("testuser"), postgres.WithPassword("testpass"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).WithStartupTimeout(30*time.Second)))
	// Terminate even when Run returns an error: it may still hand back the started container.
	defer func() {
		if pg != nil {
			_ = pg.Terminate(ctx)
		}
	}()
	if err != nil {
		log.Printf("Failed to start postgres container: %v", err)
		return 1
	}
	if testDBURL, err = pg.ConnectionString(ctx, "sslmode=disable"); err != nil {
		log.Printf("Failed to get postgres connection string: %v", err)
		return 1
	}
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
		case "DB_URL":
			return testDBURL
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
		switch k {
		case "HTTP_PORT":
			return porttest.Sentinel
		case "DB_URL":
			return testDBURL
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
	go func() {
		done <- run(ctx, testEnv(map[string]string{"GEO_UNSERVED_CITIES": "Atlantis, Nowhere", "GEO_GAZETTEER_STRICT": "false"}))
	}()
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

// qualify posts a one-item qualification check for a street in a city and returns its result.
func qualify(t *testing.T, port, city string) any {
	t.Helper()
	c := post(t, "http://127.0.0.1:"+port+"/tmf-api/serviceQualificationManagement/v4/checkServiceQualification",
		`{"serviceQualificationItem":[{"id":"1","service":{"place":[{"streetName":"Main St","city":"`+city+`"}]}}]}`)
	return c["serviceQualificationItem"].([]any)[0].(map[string]any)["qualificationResult"]
}

// By default the gazetteer is the whole footprint: a street it does not list is not served, in
// any city (no city is refused by name, so "Nowhere" is judged by the gazetteer like the rest).
func TestRun_DefaultsToStrictAndRefusesNoCityByName(t *testing.T) {
	url := loadGazetteer(t, "defaultstrict")
	port := boundPort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, testEnv(map[string]string{"DB_URL": url})) }()
	p := port()
	waitStatus(t, p, "/readyz", http.StatusOK)

	assert.Equal(t, "unqualified", qualify(t, p, "Nowhere"))
	assert.Equal(t, "unqualified", qualify(t, p, "Atlantis"))
	assert.Equal(t, "qualified", qualify(t, p, "Berlin"), "Main St in Berlin is in the gazetteer")

	cancel()
	require.NoError(t, <-done)
}

// Lenient mode is the opt-in: with GEO_GAZETTEER_STRICT=false and no GEO_UNSERVED_CITIES, a city
// the gazetteer does not know is served too, so "Nowhere" is no longer refused by default.
func TestRun_LenientOptInServesAnyCityWhenNoneIsUnserved(t *testing.T) {
	port := boundPort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, testEnv(map[string]string{"GEO_GAZETTEER_STRICT": "false"})) }()
	p := port()
	waitStatus(t, p, "/readyz", http.StatusOK)

	assert.Equal(t, "qualified", qualify(t, p, "Nowhere"))

	cancel()
	require.NoError(t, <-done)
}

func TestMain_Signal(t *testing.T) {
	t.Setenv("RABBITMQ_URL", testRabbitURL)
	t.Setenv("DB_URL", testDBURL)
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
	go func() {
		done <- run(runCtx, testEnv(map[string]string{"RABBITMQ_URL": url, "GEO_GAZETTEER_STRICT": "false"}))
	}()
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

func TestNewLegacyCodec(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	none, err := newLegacyCodec("")
	require.NoError(t, err)
	assert.Contains(t, buf.String(), "GEO_ADDRESS_ID_KEY is not set")
	assert.Contains(t, buf.String(), "404")
	buf.Reset()
	assert.Nil(t, none, "without a key the sealed ids of the first version are not opened")

	configured, err := newLegacyCodec("a-configured-secret-key")
	require.NoError(t, err)
	assert.Empty(t, buf.String(), "a configured key logs nothing, and never the key")
	again, err := newLegacyCodec("a-configured-secret-key")
	require.NoError(t, err)
	a := domain.Address{Street: "Main St", City: "Berlin"}
	got, err := again.Decode(configured.ID(a))
	require.NoError(t, err)
	assert.Equal(t, a, got, "a configured key opens the ids it sealed, in every process")
}

func TestRun_RequiresDBURL(t *testing.T) {
	err := run(context.Background(), testEnv(map[string]string{"DB_URL": ""}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "DB_URL environment variable is required")
}

func TestRun_DatabaseUnreachable(t *testing.T) {
	err := run(context.Background(), testEnv(map[string]string{"DB_URL": "postgres://invalid:invalid@127.0.0.1:1/invalid?sslmode=disable"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to database")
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
	return strings.Replace(testDBURL, "/geo_address_db?", "/"+name+"?", 1)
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
	require.NoError(t, db.Exec("CREATE TABLE addresses (id int)").Error)

	err = run(context.Background(), testEnv(map[string]string{"DB_URL": url}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to run migrations")
}

func get(t *testing.T, url string) (int, map[string]any) {
	t.Helper()
	resp, err := http.Get(url)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// startService runs the service on env and returns its base URL and a stop that waits for it.
func startService(t *testing.T, env map[string]string) (base string, stop func()) {
	t.Helper()
	port := boundPort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, testEnv(env)) }()
	p := port()
	waitStatus(t, p, "/readyz", http.StatusOK)
	return "http://127.0.0.1:" + p, func() {
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(30 * time.Second):
			t.Fatal("run did not stop after the context was cancelled")
		}
	}
}

// The address id is a random register key end to end: validated through the real wiring, the id
// and the href carry no part of the address; the same address keeps its id; the id retrieves it,
// and still does after the service restarted (the register is in the database, not in the
// process); an id of the first sealed format resolves to the same register id.
func TestRun_IssuesRegisterIDsThatSurviveARestart(t *testing.T) {
	env := map[string]string{"DB_URL": newDatabase(t, "ids"), "GEO_ADDRESS_ID_KEY": "an-integration-secret"}
	base, stop := startService(t, env)

	api := base + "/tmf-api/geographicAddressManagement/v4/"
	body := `{"submittedGeographicAddress":{"streetName":"Confidential Allee","streetNr":"7741","city":"Berlin"}}`
	valid := post(t, api+"geographicAddressValidation", body)["validGeographicAddress"].(map[string]any)
	id, href := valid["id"].(string), valid["href"].(string)
	assert.True(t, domain.IsAddressID(id))
	for _, leak := range []string{"Confidential", "7741", "Berlin"} {
		assert.NotContains(t, href, leak)
	}
	again := post(t, api+"geographicAddressValidation", body)["validGeographicAddress"].(map[string]any)
	assert.Equal(t, id, again["id"])
	stop()

	base, stop = startService(t, env)
	defer stop()
	code, got := get(t, base+href)
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, valid, got)

	codec, err := domain.NewIDCodec([]byte("an-integration-secret"))
	require.NoError(t, err)
	legacy := codec.ID(domain.Address{Street: "Confidential Allee", Number: "7741", City: "Berlin"})
	code, got = get(t, base+"/tmf-api/geographicAddressManagement/v4/geographicAddress/"+legacy)
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, valid, got, "the sealed id of the first version resolves to the register id")

	code, _ = get(t, base+"/tmf-api/geographicAddressManagement/v4/geographicAddress/"+domain.NewAddressID())
	assert.Equal(t, http.StatusNotFound, code)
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

// docker-compose.yml gives geo-address a fixed, dev-only key, so the sealed ids of the first
// version keep resolving on the default dev stack. The default must be accepted by the service
// (at least MinIDKeyLen bytes), must be labelled as dev-only, and an id sealed under it must
// still open under a codec built from the same key (the restarted process); the compose file
// must also give the service its database.
func TestComposeDefaults(t *testing.T) {
	raw, err := os.ReadFile("../../docker-compose.yml")
	require.NoError(t, err)
	compose := string(raw)

	m := regexp.MustCompile(`GEO_ADDRESS_ID_KEY=\$\{GEO_ADDRESS_ID_KEY:-([^}]+)\}`).FindStringSubmatch(compose)
	require.NotNil(t, m, "docker-compose.yml must give GEO_ADDRESS_ID_KEY a default")
	key := m[1]
	assert.GreaterOrEqual(t, len(key), domain.MinIDKeyLen)
	assert.Contains(t, strings.ToLower(key), "dev-only", "the key literal says it is dev-only")
	assert.Contains(t, compose, "development only, never use outside compose")
	assert.Contains(t, compose, "DB_URL=postgres://postgres:password@postgres:5432/tmf_geo_address_db?sslmode=disable")

	sealer, err := newLegacyCodec(key)
	require.NoError(t, err, "the service accepts the compose default")
	a := domain.Address{Street: "Main St", City: "Berlin"}
	id := sealer.ID(a)
	after, err := newLegacyCodec(key) // the restarted process
	require.NoError(t, err)
	got, err := after.Decode(id)
	require.NoError(t, err)
	assert.Equal(t, a, got)

	initSQL, err := os.ReadFile("../../scripts/db-init.sql")
	require.NoError(t, err)
	assert.Contains(t, string(initSQL), "CREATE DATABASE tmf_geo_address_db;")
}

// GORM's default logger prints a failed statement with its parameters inlined, which would put the
// street and city of an address in the service log. The pool run opens must log neither: a
// Register the schema refuses (a street longer than the column) writes no address to stdout.
func TestOpenDB_NeverLogsTheAddressOfAFailedWrite(t *testing.T) {
	url := newDatabase(t, "nolog")
	require.NoError(t, migrateUp(url))
	db, err := openDB(url, testEnv(nil))
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()

	street := "Secret" + strings.Repeat("x", 201)
	var werr error
	out := captureStdout(t, func() {
		_, werr = repository.NewRegister(db).Register(context.Background(), domain.Address{Street: street, City: "Hiddenstadt"})
	})
	require.Error(t, werr)
	assert.NotContains(t, out, "Secret")
	assert.NotContains(t, out, "Hiddenstadt")
	assert.NotContains(t, werr.Error(), "Hiddenstadt")
}

func TestParseStrict(t *testing.T) {
	for in, want := range map[string]bool{"": true, "false": false, "0": false, "true": true, "TRUE": true, "1": true} {
		got, err := parseStrict(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	_, err := parseStrict("sometimes")
	assert.ErrorContains(t, err, `GEO_GAZETTEER_STRICT must be true or false, got "sometimes"`)
}

func TestRun_RejectsAnInvalidGazetteerStrictFlag(t *testing.T) {
	err := run(context.Background(), testEnv(map[string]string{"GEO_GAZETTEER_STRICT": "maybe"}))
	assert.ErrorContains(t, err, "GEO_GAZETTEER_STRICT")
}

// loadGazetteer migrates a fresh database and loads two entries, as the operator's seed script
// does: the whole of Main St in ZONE_B / FTTH and its even side from 10 to 20 in ZONE_C / VDSL.
func loadGazetteer(t *testing.T, prefix string) string {
	t.Helper()
	url := newDatabase(t, prefix)
	require.NoError(t, migrateUp(url))
	db, err := openDB(url, testEnv(nil))
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()
	require.NoError(t, db.Exec(`INSERT INTO gazetteer_ranges (city, street, number_from, number_to, parity, zone_id, technology) VALUES
		('Berlin', 'Main St', NULL, NULL, 'all', 'ZONE_B', 'FTTH'),
		('Berlin', 'Main St', 10, 20, 'even', 'ZONE_C', 'VDSL')`).Error)
	return url
}

// The gazetteer end to end through the real wiring: REST and the broker answer with the zone and
// technology of the street, an address it lacks gets the default (or, strict, is out of the
// footprint), and the reply keeps the same fields.
func TestRun_AnswersFromTheGazetteer(t *testing.T) {
	url := loadGazetteer(t, "gazetteer")
	for _, strict := range []bool{false, true} {
		env := map[string]string{"DB_URL": url, "GEO_GAZETTEER_STRICT": strconv.FormatBool(strict)}
		port := boundPort(t)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- run(ctx, testEnv(env)) }()
		p := port()
		waitStatus(t, p, "/readyz", http.StatusOK)

		client, err := prabbit.NewRPCClient(testRabbitURL)
		require.NoError(t, err)
		ask := func(street, number string) map[string]any {
			reqCtx, cancelReq := context.WithTimeout(ctx, 20*time.Second)
			defer cancelReq()
			raw, err := client.RequestToExchange(reqCtx, "ex.domain.market", "query.gis.geography.check",
				map[string]any{"address": map[string]any{"street": street, "number": number, "city": "Berlin"}})
			require.NoError(t, err)
			var out map[string]any
			require.NoError(t, json.Unmarshal(raw, &out))
			return out
		}
		assert.Equal(t, map[string]any{"inFootprint": true, "zoneId": "ZONE_B", "technology": "FTTH"}, ask("main st", "3"))
		assert.Equal(t, map[string]any{"inFootprint": true, "zoneId": "ZONE_C", "technology": "VDSL"}, ask("Main St", "14"))
		if strict {
			assert.Equal(t, map[string]any{"inFootprint": false, "reason": "OUT_OF_FOOTPRINT"}, ask("Elm St", "1"))
		} else {
			assert.Equal(t, map[string]any{"inFootprint": true, "zoneId": "ZONE_A", "technology": "GPON"}, ask("Elm St", "1"))
		}

		c := post(t, "http://127.0.0.1:"+p+"/tmf-api/serviceQualificationManagement/v4/checkServiceQualification",
			`{"serviceQualificationItem":[{"id":"1","service":{"place":[{"streetName":"Main St","streetNr":"14","city":"Berlin"}]}}]}`)
		chars := c["serviceQualificationItem"].([]any)[0].(map[string]any)["service"].(map[string]any)["serviceCharacteristic"]
		assert.Contains(t, chars, map[string]any{"name": "zoneId", "value": "ZONE_C"})

		require.NoError(t, client.Close())
		cancel()
		require.NoError(t, <-done)
	}
}

// A gazetteer lookup that fails (the table is gone) logs and returns nothing of the address:
// GORM's logger is off, and the error carries no parameter values.
func TestOpenDB_NeverLogsTheAddressOfAFailedGazetteerLookup(t *testing.T) {
	url := newDatabase(t, "gazetteer_nolog")
	require.NoError(t, migrateUp(url))
	db, err := openDB(url, testEnv(nil))
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()
	require.NoError(t, db.Exec("DROP TABLE gazetteer_ranges").Error)

	var lerr error
	out := captureStdout(t, func() {
		_, _, lerr = repository.NewGazetteer(db).Lookup(context.Background(), domain.Address{Street: "Secretstrasse", Number: "7741", City: "Hiddenstadt"})
	})
	require.Error(t, lerr)
	for _, leak := range []string{"Secretstrasse", "7741", "Hiddenstadt"} {
		assert.NotContains(t, out, leak)
		assert.NotContains(t, lerr.Error(), leak)
	}
}

// The stored checks end to end through the real wiring: a check and a validation are served again
// from their hrefs, the list filters by specification, and the specification table decides
// feasibility per specification (GPON on the default zone: CFS_HSI yes, CFS_DSL no).
func TestRun_StoresChecksAndValidations(t *testing.T) {
	base, stop := startService(t, map[string]string{
		"DB_URL": newDatabase(t, "stored"), "GEO_GAZETTEER_STRICT": "false", "GEO_SPEC_TECHNOLOGIES": "CFS_HSI=GPON,FTTH;CFS_DSL=VDSL",
	})
	defer stop()

	item := func(spec string) string {
		return `{"id":"` + spec + `","service":{"serviceSpecification":{"id":"` + spec + `"},"place":[{"streetName":"Main St","city":"Berlin"}]}}`
	}
	c := post(t, base+"/tmf-api/serviceQualificationManagement/v4/checkServiceQualification",
		`{"serviceQualificationItem":[`+item("CFS_HSI")+`,`+item("CFS_DSL")+`]}`)
	href := c["href"].(string)
	assert.True(t, strings.HasSuffix(href, "/checkServiceQualification/"+c["id"].(string)))
	items := c["serviceQualificationItem"].([]any)
	assert.Equal(t, "qualified", items[0].(map[string]any)["qualificationResult"])
	assert.Equal(t, "unqualified", items[1].(map[string]any)["qualificationResult"])

	code, got := get(t, base+href)
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, c, got)
	code, _ = get(t, base+"/tmf-api/serviceQualificationManagement/v4/checkServiceQualification/"+domain.NewResourceID())
	assert.Equal(t, http.StatusNotFound, code)

	resp, err := http.Get(base + "/tmf-api/serviceQualificationManagement/v4/checkServiceQualification?serviceSpecification.id=CFS_DSL&qualificationResult=unqualified")
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	var list []map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&list))
	require.Len(t, list, 1)
	assert.Equal(t, c["id"], list[0]["id"])
	assert.Equal(t, "1", resp.Header.Get("X-Total-Count"))

	v := post(t, base+"/tmf-api/geographicAddressManagement/v4/geographicAddressValidation",
		`{"submittedGeographicAddress":{"streetName":"Main St","city":"Berlin"}}`)
	code, gotV := get(t, base+v["href"].(string))
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, v, gotV)
}

func TestRun_RejectsInvalidSpecTechnologies(t *testing.T) {
	err := run(context.Background(), testEnv(map[string]string{"GEO_SPEC_TECHNOLOGIES": "CFS_HSI"}))
	assert.ErrorContains(t, err, "specification technologies")
}

// The stored checks and validations hold addresses: when their statements fail (the tables are
// gone) neither GORM's logger nor the errors name the street, the number or the city.
func TestOpenDB_NeverLogsTheAddressOfAFailedCheckOrValidation(t *testing.T) {
	url := newDatabase(t, "records_nolog")
	require.NoError(t, migrateUp(url))
	db, err := openDB(url, testEnv(nil))
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()
	require.NoError(t, db.Exec("DROP TABLE service_qualification_items, service_qualification_checks, address_validations").Error)

	a := domain.Address{Street: "Secretstrasse", Number: "7741", City: "Hiddenstadt"}
	recs := repository.NewRecords(db)
	ctx := context.Background()
	var errs []error
	out := captureStdout(t, func() {
		_, e1 := recs.SaveCheck(ctx, domain.Check{State: "done", Items: []domain.CheckItem{{Address: a, SpecificationID: "Secretspec"}}})
		_, e2 := recs.SaveValidation(ctx, domain.Validation{State: "done", Result: "fail", Submitted: a})
		_, e3 := recs.FindCheck(ctx, domain.NewResourceID())
		_, e4 := recs.FindValidation(ctx, domain.NewResourceID())
		_, _, e5 := recs.ListChecks(ctx, domain.CheckFilter{SpecificationID: "Secretspec", Limit: 5})
		errs = []error{e1, e2, e3, e4, e5}
	})
	for _, e := range errs {
		require.Error(t, e)
		for _, leak := range []string{"Secretstrasse", "7741", "Hiddenstadt", "Secretspec"} {
			assert.NotContains(t, e.Error(), leak)
		}
	}
	for _, leak := range []string{"Secretstrasse", "7741", "Hiddenstadt", "Secretspec"} {
		assert.NotContains(t, out, leak)
	}
}
