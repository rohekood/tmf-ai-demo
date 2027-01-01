package main

import (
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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/api/types/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/outbox"
	"tmf/pkg/porttest"
	"tmf/pkg/rabbitmq"
	"tmf/services/service-catalog/internal/adapter/httpserver"
)

// adminURL is the test Postgres (database admin_db), set by TestMain.
var adminURL string

// brokerURL is the RABBITMQ_URL the tests pass; newPublisher is replaced by a recording fake, so
// nothing dials it.
const brokerURL = "amqp://guest:guest@broker.invalid:5672/"

// sent is one event the fake publisher received.
type sent struct {
	Exchange, Key, Body string
	User, Correlation   any
}

// fakePublisher records what the relay publishes; it stands in for the broker.
type fakePublisher struct {
	mu     sync.Mutex
	events []sent
	closed atomic.Bool
}

func (f *fakePublisher) Publish(ctx context.Context, exchange, key string, body any) error {
	raw, _ := json.Marshal(body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, sent{Exchange: exchange, Key: key, Body: string(raw),
		User: ctx.Value(rabbitmq.Key(rabbitmq.HeaderUserID)), Correlation: ctx.Value(rabbitmq.Key(rabbitmq.HeaderCorrelationID))})
	return nil
}
func (f *fakePublisher) PublishToQueue(context.Context, string, string, any) error { return nil }
func (f *fakePublisher) DeclareTopicExchange(string, bool, bool, bool, bool) error { return nil }
func (f *fakePublisher) Close() error                                              { f.closed.Store(true); return nil }

func (f *fakePublisher) snapshot() []sent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sent(nil), f.events...)
}

// useFakePublisher swaps newPublisher for the duration of the test and returns the fake.
func useFakePublisher(t *testing.T) *fakePublisher {
	t.Helper()
	fake := &fakePublisher{}
	orig := newPublisher
	newPublisher = func(url string) (rabbitmq.Publisher, error) {
		assert.Equal(t, brokerURL, url)
		return fake, nil
	}
	t.Cleanup(func() { newPublisher = orig })
	return fake
}

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

func runTests(m *testing.M) int {
	ctx := context.Background()
	pg, err := postgres.Run(ctx, "postgres:15",
		postgres.WithDatabase("admin_db"),
		postgres.WithUsername("postgres"),
		postgres.WithPassword("password"),
		// Ready means a query over the published port succeeds (the initial throw-away server only
		// listens on a unix socket, and the host mapping can lag the log line), polled until the
		// timeout. The ForSQL wait is an unproven mitigation for a one-off 64s startup failure (not
		// reproduced); if it recurs elsewhere, move the wait into one shared test helper.
		testcontainers.WithWaitStrategy(
			wait.ForSQL("5432/tcp", "pgx", func(host string, port network.Port) string {
				return fmt.Sprintf("postgres://postgres:password@%s:%s/admin_db?sslmode=disable", host, port.Port())
			}).WithStartupTimeout(60*time.Second).WithPollInterval(250*time.Millisecond)),
	)
	// Terminate even when Run fails: it may still hand back the started container.
	defer func() {
		if pg != nil {
			_ = pg.Terminate(ctx)
		}
	}()
	if err != nil {
		log.Printf("failed to start postgres: %v", err)
		return 1
	}
	if adminURL, err = pg.ConnectionString(ctx, "sslmode=disable"); err != nil {
		log.Printf("failed to get the postgres connection string: %v", err)
		return 1
	}

	// HTTP_PORT=0 is never valid configuration, so tests ask for a kernel-assigned port with the
	// sentinel value, which the listen seam turns into port 0.
	defaultPort = porttest.Sentinel
	realListen := listen
	listen = func(addr string, h http.Handler) (*httpserver.Server, error) {
		return realListen(porttest.Rewrite(addr), h)
	}
	return m.Run()
}

var dbCounter atomic.Int64

// newDatabase creates an empty, uniquely named database and returns its URL; it is dropped when
// the test ends.
func newDatabase(t *testing.T) string {
	t.Helper()
	name := fmt.Sprintf("main_%d_%d", dbCounter.Add(1), time.Now().UnixNano())
	admin, err := gorm.Open(gormPostgres.Open(adminURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := admin.DB()
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)").Error
		_ = sqlDB.Close()
	})
	require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
	return strings.Replace(adminURL, "/admin_db?", "/"+name+"?", 1)
}

func envOf(vars map[string]string) func(string) string {
	return func(k string) string { return vars[k] }
}

// startRun runs the service in the background on a fresh database and returns the address it
// bound, a cancel func and the channel run's result arrives on.
func startRun(t *testing.T) (addr string, stopRun func(), done chan error, fake *fakePublisher) {
	t.Helper()
	fake = useFakePublisher(t)
	bound := porttest.NewBound()
	orig := listen
	listen = func(a string, h http.Handler) (*httpserver.Server, error) {
		srv, err := orig(a, h)
		if err == nil {
			bound.Record(srv.Addr())
		}
		return srv, err
	}
	t.Cleanup(func() { listen = orig })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done = make(chan error, 1)
	url := newDatabase(t)
	go func() { done <- run(ctx, envOf(map[string]string{"DB_URL": url, "RABBITMQ_URL": brokerURL})) }()
	return "127.0.0.1:" + bound.Wait(t, "http server"), cancel, done, fake
}

func call(t *testing.T, method, url, body string) (int, string) {
	t.Helper()
	return callAs(t, method, url, body, nil)
}

func callAs(t *testing.T, method, url, body string, headers map[string]string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	require.NoError(t, err)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(out)
}

const api = "/tmf-api/serviceCatalogManagement/v4/serviceSpecification"

func TestRun_ServesTheAPIAndTheProbesOverTheMigratedDatabase(t *testing.T) {
	addr, stop, done, fake := startRun(t)
	base := "http://" + addr

	code, _ := call(t, http.MethodGet, base+"/healthz", "")
	assert.Equal(t, http.StatusOK, code)
	code, _ = call(t, http.MethodGet, base+"/readyz", "")
	assert.Equal(t, http.StatusOK, code)

	// The migrations seed nothing: a new service starts with an empty catalog.
	code, body := call(t, http.MethodGet, base+api, "")
	require.Equal(t, http.StatusOK, code, body)
	assert.JSONEq(t, `[]`, body)
	code, _ = call(t, http.MethodGet, base+api+"/CFS_HSI", "")
	assert.Equal(t, http.StatusNotFound, code, "the broadband specifications are loaded by the operator seed")

	// The API creates a specification and one that depends on it (the ids are generated).
	code, body = call(t, http.MethodPost, base+api, `{"name":"GPON CFS","@type":"ResourceFacingServiceSpecification"}`)
	require.Equal(t, http.StatusCreated, code, body)
	var rfs struct{ ID string }
	require.NoError(t, json.Unmarshal([]byte(body), &rfs))
	code, body = call(t, http.MethodPost, base+api,
		`{"name":"Voice CFS","@type":"CustomerFacingServiceSpecification","serviceSpecRelationship":[{"id":"`+rfs.ID+`","relationshipType":"dependency"}]}`)
	assert.Equal(t, http.StatusCreated, code, body)

	stop()
	select {
	case err := <-done:
		assert.NoError(t, err, "a cancelled context is a clean shutdown")
	case <-time.After(30 * time.Second):
		t.Fatal("run did not return after its context was cancelled")
	}
	assert.True(t, fake.closed.Load(), "the publisher is closed on shutdown")
}

// A change over REST reaches the broker: the relay publishes the outbox row to ex.domain.service
// with the caller's user and correlation id.
func TestRun_PublishesTheEventsOfRESTWrites(t *testing.T) {
	addr, stop, done, fake := startRun(t)
	defer func() {
		stop()
		assert.NoError(t, <-done)
	}()
	base := "http://" + addr
	hdr := map[string]string{"X-User-ID": "alice", "X-Correlation-ID": "corr-42"}

	code, body := callAs(t, http.MethodPost, base+api, `{"name":"Voice CFS","@type":"CustomerFacingServiceSpecification"}`, hdr)
	require.Equal(t, http.StatusCreated, code, body)
	var created struct{ ID string }
	require.NoError(t, json.Unmarshal([]byte(body), &created))
	code, body = callAs(t, http.MethodPatch, base+api+"/"+created.ID, `{"description":"d"}`,
		map[string]string{"X-User-ID": "alice", "X-Correlation-ID": "corr-42", "Content-Type": "application/merge-patch+json"})
	require.Equal(t, http.StatusOK, code, body)
	code, body = callAs(t, http.MethodDelete, base+api+"/"+created.ID, "", hdr)
	require.Equal(t, http.StatusNoContent, code, body)

	require.Eventually(t, func() bool { return len(fake.snapshot()) == 3 }, 30*time.Second, 50*time.Millisecond)
	got := fake.snapshot()
	for i, key := range []string{"evt.service.specification.created", "evt.service.specification.updated", "evt.service.specification.deleted"} {
		assert.Equal(t, "ex.domain.service", got[i].Exchange)
		assert.Equal(t, key, got[i].Key)
		assert.Equal(t, "alice", got[i].User)
		assert.Equal(t, "corr-42", got[i].Correlation)
		assert.Contains(t, got[i].Body, created.ID)
	}
}

func TestRun_RejectsInvalidOutboxRetention(t *testing.T) {
	for _, bad := range []string{"soon", "0s", "-1h"} {
		err := run(context.Background(), envOf(map[string]string{
			"DB_URL": "postgres://unreachable.invalid/db", "RABBITMQ_URL": brokerURL, "SERVICE_CATALOG_OUTBOX_RETENTION": bad,
		}))
		require.Error(t, err, bad)
		assert.Contains(t, err.Error(), "SERVICE_CATALOG_OUTBOX_RETENTION", bad)
	}
}

// run starts the pruner of published outbox rows and waits for it to stop before returning.
func TestRun_StartsAndStopsTheOutboxPruner(t *testing.T) {
	started, stopped := make(chan struct{}), make(chan struct{})
	orig := runOutboxPruner
	runOutboxPruner = func(ctx context.Context, _ *outbox.Pruner) {
		close(started)
		<-ctx.Done()
		close(stopped)
	}
	defer func() { runOutboxPruner = orig }()
	_, stop, done, _ := startRun(t)

	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("the pruner did not start")
	}
	stop()
	require.NoError(t, <-done)
	select {
	case <-stopped:
	default:
		t.Fatal("run returned before the pruner stopped")
	}
}

func TestNewPublisher_FailsWhenTheBrokerIsUnreachable(t *testing.T) {
	_, err := newPublisher("amqp://guest:guest@127.0.0.1:1/")
	assert.Error(t, err)
}

func TestRun_RejectsMissingOrInvalidConfigurationBeforeConnecting(t *testing.T) {
	err := run(context.Background(), envOf(nil))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "DB_URL")

	err = run(context.Background(), envOf(map[string]string{"DB_URL": "postgres://unreachable.invalid/db"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "RABBITMQ_URL")

	err = run(context.Background(), envOf(map[string]string{"DB_URL": "postgres://unreachable.invalid/db", "RABBITMQ_URL": brokerURL, "HTTP_PORT": "0"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid HTTP_PORT")
}

func TestRun_FailsWhenTheDatabaseIsUnreachable(t *testing.T) {
	err := run(context.Background(), envOf(map[string]string{"DB_URL": "postgres://nobody:x@127.0.0.1:1/none?sslmode=disable", "RABBITMQ_URL": brokerURL}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to database")
}

func TestRun_FailsWhenMigrationsFail(t *testing.T) {
	orig := migrate
	migrate = func(string) error { return errors.New("migration refused") }
	defer func() { migrate = orig }()

	err := run(context.Background(), envOf(map[string]string{"DB_URL": newDatabase(t), "RABBITMQ_URL": brokerURL}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "migration refused")
}

func TestRun_FailsWhenThePublisherCannotBeCreated(t *testing.T) {
	orig := newPublisher
	newPublisher = func(string) (rabbitmq.Publisher, error) { return nil, errors.New("broker refused") }
	defer func() { newPublisher = orig }()

	err := run(context.Background(), envOf(map[string]string{"DB_URL": newDatabase(t), "RABBITMQ_URL": brokerURL}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create publisher")
	assert.Contains(t, err.Error(), "broker refused")
}

func TestRun_FailsWhenThePortIsTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)

	useFakePublisher(t)
	err = run(context.Background(), envOf(map[string]string{"DB_URL": newDatabase(t), "RABBITMQ_URL": brokerURL, "HTTP_PORT": port}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to start http server")
}

func TestMain_StopsOnSIGINT(t *testing.T) {
	useFakePublisher(t)
	t.Setenv("DB_URL", newDatabase(t))
	t.Setenv("RABBITMQ_URL", brokerURL)
	// Interrupt once the server is listening: main has installed its signal handler by then, so
	// the signal cancels its context instead of killing the test process.
	orig := listen
	listen = func(a string, h http.Handler) (*httpserver.Server, error) {
		srv, err := orig(a, h)
		if err == nil {
			p, findErr := os.FindProcess(os.Getpid())
			require.NoError(t, findErr)
			require.NoError(t, p.Signal(os.Interrupt))
		}
		return srv, err
	}
	defer func() { listen = orig }()

	main() // returns once the interrupt cancels its context
}

func TestMain_ExitsWithOneWhenRunFails(t *testing.T) {
	t.Setenv("DB_URL", "")
	t.Setenv("RABBITMQ_URL", brokerURL)
	code := -1
	orig := exit
	exit = func(c int) { code = c }
	defer func() { exit = orig }()

	main()

	assert.Equal(t, 1, code)
}
