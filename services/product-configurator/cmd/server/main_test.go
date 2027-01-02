package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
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
)

var testDBURL string

func TestMain(m *testing.M) { os.Exit(runTests(m)) }

// runTests starts the database and runs the tests; the container is terminated by the defer.
func runTests(m *testing.M) int {
	if err := os.Chdir("../../"); err != nil { // the migrations path is relative to the service root
		log.Printf("Failed to chdir: %v", err)
		return 1
	}
	ctx := context.Background()
	pg, err := postgres.Run(ctx, "postgres:15",
		postgres.WithDatabase("configurator_db"), postgres.WithUsername("testuser"), postgres.WithPassword("testpass"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).WithStartupTimeout(30*time.Second)),
	)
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
	defaultPort = porttest.Sentinel
	listen = func(addr string, h http.Handler) (*health.Server, error) {
		return health.Listen(porttest.Rewrite(addr), h)
	}
	return m.Run()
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

// fakeClient answers the catalog queries from a table, like the catalog service does.
type fakeClient struct {
	replies map[string]string
	closed  bool
}

func (f *fakeClient) RequestToExchange(_ context.Context, _, key string, _ any) ([]byte, error) {
	r, ok := f.replies[key]
	if !ok {
		return nil, errors.New("no route for " + key)
	}
	return []byte(r), nil
}
func (f *fakeClient) Connection() *amqp.Connection { return nil }
func (f *fakeClient) Close() error                 { f.closed = true; return nil }

func useClient(t *testing.T, c rpcClient, err error) {
	t.Helper()
	orig := newRPCClient
	newRPCClient = func(string) (rpcClient, error) { return c, err }
	t.Cleanup(func() { newRPCClient = orig })
}

// newDatabase creates an empty database next to the shared test one and returns its URL.
func newDatabase(t *testing.T, name string) string {
	t.Helper()
	admin, err := gorm.Open(gormPostgres.Open(testDBURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := admin.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, admin.Exec("DROP DATABASE IF EXISTS "+name+" WITH (FORCE)").Error)
	require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
	t.Cleanup(func() { _ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)").Error })
	return strings.Replace(testDBURL, "/configurator_db?", "/"+name+"?", 1)
}

func env(extra map[string]string) func(string) string {
	return func(k string) string { return extra[k] }
}

func send(t *testing.T, method, url, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(b)
}

const (
	checkURL  = "/tmf-api/productConfigurationManagement/v4/checkProductConfiguration"
	policyURL = "/tmf-api/policyManagement/v4/policy"
)

// The demo catalog seed, as the catalog's RPC answers it.
var catalogReplies = map[string]string{
	"query.catalog.category.list": `[{"id":"k1","name":"Internet"},{"id":"k2","name":"Fiber"},{"id":"k3","name":"Devices"}]`,
	"query.catalog.offering.list": `[
	  {"id":"f1000","name":"Fiber Internet 1000","lifecycleStatus":"Active","isSellable":true,"categoryIds":["k1","k2"]},
	  {"id":"f500","name":"Fiber Internet 500 Installed","lifecycleStatus":"Active","isSellable":true,"categoryIds":["k1","k2"]},
	  {"id":"router","name":"Wifi 6 Router","lifecycleStatus":"Active","isSellable":true,"categoryIds":["k3"]}]`,
}

func TestRun_ValidatesConfigurationsAndManagesPoliciesEndToEnd(t *testing.T) {
	client := &fakeClient{replies: catalogReplies}
	useClient(t, client, nil)
	port := boundPort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	dbURL := newDatabase(t, "e2e")
	go func() { done <- run(ctx, env(map[string]string{"DB_URL": dbURL})) }()
	base := "http://127.0.0.1:" + port() // bound after the migrations: the tables exist
	// The migrations seed nothing: load the reference policies the way an operator does.
	seed, err := os.ReadFile("../../scripts/seed/product-configurator-policies.sql")
	require.NoError(t, err)
	seedDB, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, seedDB.Exec(string(seed)).Error)
	if sqlDB, err := seedDB.DB(); err == nil {
		defer func() { _ = sqlDB.Close() }()
	}

	check := func(ids ...string) (int, map[string]any) {
		var items []string
		for _, id := range ids {
			items = append(items, `{"productOffering":{"id":"`+id+`"}}`)
		}
		status, body := send(t, "POST", base+checkURL, `{"configurationItem":[`+strings.Join(items, ",")+`]}`)
		var out map[string]any
		require.NoError(t, json.Unmarshal([]byte(body), &out), body)
		return status, out
	}

	status, out := check("f1000", "router")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, "valid", out["state"], "a line with a router")

	_, out = check("router")
	assert.Equal(t, "invalid", out["state"], "the reference rule: a router needs an access line")
	assert.Equal(t, "DEPENDENCY_MISSING", out["violation"].([]any)[0].(map[string]any)["code"])

	_, out = check("f1000", "f500")
	assert.Equal(t, "invalid", out["state"], "the reference rule: the two lines exclude each other")
	assert.Equal(t, "INCOMPATIBLE_OFFERINGS", out["violation"].([]any)[0].(map[string]any)["code"])

	// Deactivating a reference policy takes effect on the next check: the store is read per request.
	status, body := send(t, "GET", base+policyURL+"/single-access-line", "")
	require.Equal(t, http.StatusOK, status, body)
	status, body = send(t, "PATCH", base+policyURL+"/single-access-line", `{"lifecycleStatus":"Inactive"}`)
	require.Equal(t, http.StatusOK, status, body)
	_, out = check("f1000", "f500")
	assert.Equal(t, "valid", out["state"])

	// The probes: liveness is up; readiness is down here because the fake has no broker connection.
	status, _ = send(t, "GET", base+"/healthz", "")
	assert.Equal(t, http.StatusOK, status)
	status, _ = send(t, "GET", base+"/readyz", "")
	assert.Equal(t, http.StatusServiceUnavailable, status)

	cancel()
	require.NoError(t, <-done)
	assert.True(t, client.closed, "the RPC client is closed on shutdown")
}

func TestRun_AnUnreadableCatalogIs502NotValid(t *testing.T) {
	useClient(t, &fakeClient{replies: map[string]string{}}, nil)
	port := boundPort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, env(map[string]string{"DB_URL": newDatabase(t, "catalog_down")})) }()
	status, _ := send(t, "POST", "http://127.0.0.1:"+port()+checkURL, `{"configurationItem":[{"productOffering":{"id":"a"}}]}`)
	assert.Equal(t, http.StatusBadGateway, status)
	cancel()
	require.NoError(t, <-done)
}

func TestRun_NoDBURL(t *testing.T) {
	err := run(context.Background(), env(nil))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "DB_URL environment variable is required")
}

func TestRun_RejectsAnInvalidPortBeforeConnecting(t *testing.T) {
	err := run(context.Background(), env(map[string]string{"DB_URL": "postgres://unreachable.invalid/db", "HTTP_PORT": "0"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid HTTP_PORT")
}

func TestRun_BadDBURL(t *testing.T) {
	err := run(context.Background(), env(map[string]string{"DB_URL": "postgres://invalid:invalid@127.0.0.1:1/invalid?sslmode=disable"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to database")
}

func TestRun_MigrationSourceMissing(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(t.TempDir()))
	defer func() { require.NoError(t, os.Chdir(wd)) }()

	err = run(context.Background(), env(map[string]string{"DB_URL": testDBURL}))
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
	require.NoError(t, db.Exec("CREATE TABLE policies (id int)").Error)

	err = run(context.Background(), env(map[string]string{"DB_URL": url}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to run migrations")
}

func TestRun_BrokerConnectionFails(t *testing.T) {
	useClient(t, nil, errors.New("broker down"))
	err := run(context.Background(), env(map[string]string{"DB_URL": newDatabase(t, "no_broker")}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to RabbitMQ")
}

func TestRun_DefaultsTheBrokerURL(t *testing.T) {
	var got string
	orig := newRPCClient
	newRPCClient = func(url string) (rpcClient, error) { got = url; return nil, errors.New("stop here") }
	defer func() { newRPCClient = orig }()
	url := newDatabase(t, "broker_url")
	require.Error(t, run(context.Background(), env(map[string]string{"DB_URL": url})))
	assert.Equal(t, "amqp://guest:guest@localhost:5672/", got)
	require.Error(t, run(context.Background(), env(map[string]string{"DB_URL": url, "RABBITMQ_URL": "amqp://x"})))
	assert.Equal(t, "amqp://x", got)
}

func TestRun_FailsWhenThePortIsTaken(t *testing.T) {
	useClient(t, &fakeClient{}, nil)
	port := boundPort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	url := newDatabase(t, "port_taken")
	go func() { done <- run(ctx, env(map[string]string{"DB_URL": url})) }()
	taken := port()

	err := run(context.Background(), env(map[string]string{"DB_URL": url, "HTTP_PORT": taken}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to start http server")
	cancel()
	require.NoError(t, <-done)
}

func TestMain_Signal(t *testing.T) {
	useClient(t, &fakeClient{}, nil)
	t.Setenv("DB_URL", newDatabase(t, "main_signal"))
	go func() {
		time.Sleep(time.Second)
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
	assert.Equal(t, 1, code)
}

// The production client: it fails to connect to a dead broker, and connects to a real one.
func TestNewRPCClient(t *testing.T) {
	_, err := newRPCClient("amqp://guest:guest@127.0.0.1:1/")
	require.Error(t, err)

	ctx := context.Background()
	rmq, err := rabbitmq.Run(ctx, "rabbitmq:3.12-management-alpine")
	require.NoError(t, err)
	t.Cleanup(func() { _ = rmq.Terminate(ctx) })
	url, err := rmq.AmqpURL(ctx)
	require.NoError(t, err)
	require.NoError(t, awaitBroker(url, brokerReadyTimeout), "rabbitmq container started but the broker is not ready")

	c, err := newRPCClient(url)
	require.NoError(t, err)
	assert.NotNil(t, c.Connection())
	require.NoError(t, c.Close())
}
