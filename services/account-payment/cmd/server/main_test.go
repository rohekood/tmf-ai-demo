package main

import (
	"bytes"
	"context"
	"encoding/json"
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

	"tmf/pkg/porttest"
	"tmf/services/account-payment/internal/adapter/health"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

var testDBURL string

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

// runTests starts the database and runs the tests. The container is terminated by a defer, so one
// that already started is cleaned up even when something later fails.
func runTests(m *testing.M) int {
	if err := os.Chdir("../../"); err != nil {
		log.Printf("Failed to chdir: %v", err)
		return 1
	}

	ctx := context.Background()
	pgContainer, err := postgres.Run(ctx,
		"postgres:15",
		postgres.WithDatabase("account_payment_db"),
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
	if testDBURL == "" {
		log.Print("Failed to initialize testcontainers: DB URL is empty")
		return 1
	}

	defaultHealthPort = testProbePort
	listenProbes = kernelAssignedPort(listenProbes)
	return m.Run()
}

// testProbePort is the HTTP_PORT value tests use to ask for a kernel-assigned port: a valid port,
// because configuration never admits 0, that the bind turns into port 0 (porttest.Rewrite).
const testProbePort = porttest.Sentinel

// kernelAssignedPort wraps the bind so the address ":"+testProbePort binds port 0.
func kernelAssignedPort(listen func(string, http.Handler) (*health.Server, error)) func(string, http.Handler) (*health.Server, error) {
	return func(addr string, h http.Handler) (*health.Server, error) {
		return listen(porttest.Rewrite(addr), h)
	}
}

// boundPort makes the next run report the port its server bound; the kernel assigns it at the one
// bind the service performs. The returned func waits for that port.
func boundPort(t *testing.T) func() string {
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
	return func() string { t.Helper(); return bound.Wait(t, "http server") }
}

func testEnv(k string) string {
	switch k {
	case "DB_URL":
		return testDBURL
	case "HTTP_PORT":
		return testProbePort
	}
	return ""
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
	return strings.Replace(testDBURL, "/account_payment_db?", "/"+name+"?", 1)
}

func envWith(overrides map[string]string) func(string) string {
	return func(k string) string {
		if v, ok := overrides[k]; ok {
			return v
		}
		return testEnv(k)
	}
}

func TestRun_RequiresDBURL(t *testing.T) {
	err := run(context.Background(), func(string) string { return "" })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "DB_URL")
}

func TestRun_RejectsAnInvalidHTTPPortBeforeConnecting(t *testing.T) {
	err := run(context.Background(), envWith(map[string]string{"DB_URL": "postgres://unreachable.invalid/db", "HTTP_PORT": "0"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid HTTP_PORT")
}

func TestRun_BadDBURL(t *testing.T) {
	err := run(context.Background(), envWith(map[string]string{"DB_URL": "postgres://invalid:invalid@localhost:1/invalid?sslmode=disable"}))
	require.Error(t, err)
}

func TestRun_FailsWhenThePortIsTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)

	err = run(context.Background(), envWith(map[string]string{"HTTP_PORT": port}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to start http server")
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
	require.NoError(t, db.Exec("CREATE TABLE billing_accounts (id int)").Error)

	err = run(context.Background(), envWith(map[string]string{"DB_URL": url}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to run migrations")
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

func TestMain_StopsOnSignal(t *testing.T) {
	t.Setenv("DB_URL", newDatabase(t, "signal"))
	go func() {
		time.Sleep(500 * time.Millisecond)
		if p, err := os.FindProcess(os.Getpid()); err == nil {
			_ = p.Signal(os.Interrupt)
		}
	}()
	main()
}

// call sends one request to the running service and decodes a JSON object answer.
func call(t *testing.T, method, url, body string, headers ...string) (int, http.Header, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, url, bytes.NewBufferString(body))
	require.NoError(t, err)
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	var out map[string]any
	_ = json.Unmarshal(raw, &out) // a list answer is not an object: callers that need it read it separately
	return resp.StatusCode, resp.Header, out
}

// TestRun_AccountAndPaymentEndToEnd drives the real wiring over HTTP: probes, a billing account
// created and read per customer, a payment captured against the mock gateway, and the idempotency
// key's three outcomes (same request, another request, a decline stored like any result).
func TestRun_AccountAndPaymentEndToEnd(t *testing.T) {
	port := boundPort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "e2e")})) }()
	base := "http://127.0.0.1:" + port()

	require.Eventually(t, func() bool {
		resp, err := http.Get(base + "/readyz")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 60*time.Second, 10*time.Millisecond)
	code, _, _ := call(t, http.MethodGet, base+"/healthz", "")
	assert.Equal(t, http.StatusOK, code)

	const accounts = "/tmf-api/accountManagement/v4/billingAccount"
	const payments = "/tmf-api/paymentManagement/v4/payment"
	customer := uuid.NewString()

	code, _, acc := call(t, http.MethodPost, base+accounts, `{"relatedParty":[{"id":"`+customer+`","role":"customer"}]}`)
	require.Equal(t, http.StatusCreated, code)
	id := acc["id"].(string)
	code, _, _ = call(t, http.MethodPost, base+accounts, `{"relatedParty":[{"id":"`+customer+`","role":"customer"}]}`)
	assert.Equal(t, http.StatusConflict, code, "one account per customer")
	code, _, got := call(t, http.MethodGet, base+accounts+"/"+id, "")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, id, got["id"])

	body := func(value, method string) string {
		return `{"amount":{"unit":"EUR","value":` + value + `},"account":{"id":"` + id + `"},"paymentMethod":{"id":"` + method + `"}}`
	}
	code, _, first := call(t, http.MethodPost, base+payments, body("19.99", "pm-1"), "Idempotency-Key", "order-1")
	require.Equal(t, http.StatusCreated, code)
	assert.Equal(t, "done", first["status"])

	code, hdr, again := call(t, http.MethodPost, base+payments, body("19.99", "pm-1"), "Idempotency-Key", "order-1")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "true", hdr.Get("Idempotent-Replayed"))
	assert.Equal(t, first, again)

	code, _, conflict := call(t, http.MethodPost, base+payments, body("20.00", "pm-1"), "Idempotency-Key", "order-1")
	assert.Equal(t, http.StatusUnprocessableEntity, code)
	assert.Equal(t, "idempotencyKeyReused", conflict["code"])

	code, _, declined := call(t, http.MethodPost, base+payments, body("5.00", "pm-declined"), "Idempotency-Key", "order-2")
	require.Equal(t, http.StatusCreated, code)
	assert.Equal(t, "declined", declined["status"])

	code, _, read := call(t, http.MethodGet, base+payments+"/"+first["id"].(string), "")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, first, read)

	cancel()
	require.NoError(t, <-done)
}
