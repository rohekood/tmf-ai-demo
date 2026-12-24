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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/porttest"
	"tmf/services/service-catalog/internal/adapter/httpserver"
)

// adminURL is the test Postgres (database admin_db), set by TestMain.
var adminURL string

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

func runTests(m *testing.M) int {
	ctx := context.Background()
	pg, err := postgres.Run(ctx, "postgres:15",
		postgres.WithDatabase("admin_db"),
		postgres.WithUsername("postgres"),
		postgres.WithPassword("password"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).WithStartupTimeout(60*time.Second)),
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
func startRun(t *testing.T) (addr string, stopRun func(), done chan error) {
	t.Helper()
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
	go func() { done <- run(ctx, envOf(map[string]string{"DB_URL": url})) }()
	return "127.0.0.1:" + bound.Wait(t, "http server"), cancel, done
}

func call(t *testing.T, method, url, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(out)
}

const api = "/tmf-api/serviceCatalogManagement/v4/serviceSpecification"

func TestRun_ServesTheAPIAndTheProbesOverTheMigratedDatabase(t *testing.T) {
	addr, stop, done := startRun(t)
	base := "http://" + addr

	code, _ := call(t, http.MethodGet, base+"/healthz", "")
	assert.Equal(t, http.StatusOK, code)
	code, _ = call(t, http.MethodGet, base+"/readyz", "")
	assert.Equal(t, http.StatusOK, code)

	// The seeded broadband specifications are there: CFS_HSI depends on RFS_GPON.
	code, body := call(t, http.MethodGet, base+api+"/CFS_HSI", "")
	require.Equal(t, http.StatusOK, code, body)
	var cfs struct {
		Relationships []struct{ ID, RelationshipType string } `json:"serviceSpecRelationship"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &cfs))
	require.Len(t, cfs.Relationships, 1)
	assert.Equal(t, "RFS_GPON", cfs.Relationships[0].ID)

	code, body = call(t, http.MethodPost, base+api,
		`{"name":"Voice CFS","@type":"CustomerFacingServiceSpecification","serviceSpecRelationship":[{"id":"RFS_GPON","relationshipType":"dependency"}]}`)
	assert.Equal(t, http.StatusCreated, code, body)

	stop()
	select {
	case err := <-done:
		assert.NoError(t, err, "a cancelled context is a clean shutdown")
	case <-time.After(30 * time.Second):
		t.Fatal("run did not return after its context was cancelled")
	}
}

func TestRun_RejectsMissingOrInvalidConfigurationBeforeConnecting(t *testing.T) {
	err := run(context.Background(), envOf(nil))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "DB_URL")

	err = run(context.Background(), envOf(map[string]string{"DB_URL": "postgres://unreachable.invalid/db", "HTTP_PORT": "0"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid HTTP_PORT")
}

func TestRun_FailsWhenTheDatabaseIsUnreachable(t *testing.T) {
	err := run(context.Background(), envOf(map[string]string{"DB_URL": "postgres://nobody:x@127.0.0.1:1/none?sslmode=disable"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to database")
}

func TestRun_FailsWhenMigrationsFail(t *testing.T) {
	orig := migrate
	migrate = func(string) error { return errors.New("migration refused") }
	defer func() { migrate = orig }()

	err := run(context.Background(), envOf(map[string]string{"DB_URL": newDatabase(t)}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "migration refused")
}

func TestRun_FailsWhenThePortIsTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)

	err = run(context.Background(), envOf(map[string]string{"DB_URL": newDatabase(t), "HTTP_PORT": port}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to start http server")
}

func TestMain_StopsOnSIGINT(t *testing.T) {
	t.Setenv("DB_URL", newDatabase(t))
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
	code := -1
	orig := exit
	exit = func(c int) { code = c }
	defer func() { exit = orig }()

	main()

	assert.Equal(t, 1, code)
}
