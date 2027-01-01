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

	"github.com/moby/moby/api/types/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/apiauth/apiauthtest"
	"tmf/pkg/porttest"
	"tmf/services/promotion/internal/adapter/httpserver"
)

// adminURL is the test Postgres (database admin_db), set by TestMain.
var adminURL string

// testIssuer is the token issuer the service under test trusts, started by runTests.
var testIssuer *apiauthtest.Issuer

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
		// listens on a unix socket, and the host mapping can lag the log line), polled until the timeout.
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
	var stop func()
	testIssuer, stop = apiauthtest.Start()
	defer stop()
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

// authEnv is the auth configuration of the tests: the test issuer and its audience.
func authEnv() map[string]string {
	return map[string]string{"AUTH_ISSUER_URL": testIssuer.URL, "AUTH_AUDIENCE": apiauthtest.Audience}
}

func env(dbURL string, extra ...string) func(string) string {
	vars := authEnv()
	vars["DB_URL"] = dbURL
	for i := 0; i+1 < len(extra); i += 2 {
		vars[extra[i]] = extra[i+1]
	}
	return envOf(vars)
}

// startRun runs the service in the background on a fresh database and returns the address it
// bound, a cancel func and the channel run's result arrives on.
func startRun(t *testing.T, extra ...string) (addr string, stopRun func(), done chan error) {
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
	go func() { done <- run(ctx, env(url, extra...)) }()
	return "127.0.0.1:" + bound.Wait(t, "http server"), cancel, done
}

func call(t *testing.T, tok, method, url, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	require.NoError(t, err)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	if method == http.MethodPatch {
		req.Header.Set("Content-Type", "application/merge-patch+json")
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(out)
}

const api = "/tmf-api/promotionManagement/v4/promotion"

const winter = `{"name":"Winter 15","lifecycleStatus":"release",
 "validFor":{"startDateTime":"2027-01-01T00:00:00Z","endDateTime":"2027-03-01T00:00:00Z"},
 "pattern":[{"name":"winter-15","criteriaGroup":[],"action":[
  {"actionType":"percentage","actionValue":"15","actionEntityRef":{"id":"5b7e0d0a-0000-4000-8000-000000000001","@referredType":"ProductOffering"}}]}]}`

func TestRun_ServesTheAPIAndTheProbesOverTheMigratedDatabase(t *testing.T) {
	addr, stop, done := startRun(t)
	base := "http://" + addr
	ops := testIssuer.Token(apiauthtest.Claims{Sub: "ops", Scopes: []string{"promotion:read", "promotion:write"}})

	// The probes are open.
	for _, p := range []string{"/healthz", "/readyz", "/health"} {
		code, body := call(t, "", http.MethodGet, base+p, "")
		assert.Equal(t, http.StatusOK, code, p+body)
	}
	// Everything else needs a token, an unknown path included.
	for _, p := range []string{api, api + "/x", "/nope"} {
		code, _ := call(t, "", http.MethodGet, base+p, "")
		assert.Equal(t, http.StatusUnauthorized, code, p)
	}

	code, body := call(t, ops, http.MethodGet, base+api, "")
	require.Equal(t, http.StatusOK, code, body)
	assert.JSONEq(t, `[]`, body, "a new service starts with no promotion")

	code, body = call(t, ops, http.MethodPost, base+api, winter)
	require.Equal(t, http.StatusCreated, code, body)
	var created struct {
		ID, Href, LastUpdate string
	}
	require.NoError(t, json.Unmarshal([]byte(body), &created))
	assert.NotEmpty(t, created.ID)
	assert.Equal(t, api+"/"+created.ID, created.Href)
	assert.NotEmpty(t, created.LastUpdate)

	code, body = call(t, ops, http.MethodPatch, base+api+"/"+created.ID, `{"lifecycleStatus":"suspend"}`)
	require.Equal(t, http.StatusOK, code, body)
	code, body = call(t, ops, http.MethodGet, base+api+"?lifecycleStatus=suspend", "")
	require.Equal(t, http.StatusOK, code, body)
	assert.Contains(t, body, created.ID)
	code, body = call(t, ops, http.MethodGet, base+api+"?lifecycleStatus=release", "")
	require.Equal(t, http.StatusOK, code, body)
	assert.JSONEq(t, `[]`, body)

	code, _ = call(t, ops, http.MethodPost, base+api, `{"name":"x","pattern":[]}`)
	assert.Equal(t, http.StatusUnprocessableEntity, code)
	code, _ = call(t, ops, http.MethodDelete, base+api+"/"+created.ID, "")
	assert.Equal(t, http.StatusNoContent, code)
	code, _ = call(t, ops, http.MethodGet, base+api+"/"+created.ID, "")
	assert.Equal(t, http.StatusNotFound, code)

	stop()
	select {
	case err := <-done:
		assert.NoError(t, err, "a cancelled context is a clean shutdown")
	case <-time.After(30 * time.Second):
		t.Fatal("run did not return after its context was cancelled")
	}
}

// The scopes are enforced over the real service: a read token cannot write, a write token cannot read.
func TestRun_EnforcesTheScopes(t *testing.T) {
	addr, stop, done := startRun(t)
	defer func() {
		stop()
		assert.NoError(t, <-done)
	}()
	base := "http://" + addr
	read := testIssuer.Token(apiauthtest.Claims{Sub: "r", Scopes: []string{"promotion:read"}})
	write := testIssuer.Token(apiauthtest.Claims{Sub: "w", Scopes: []string{"promotion:write"}})

	code, _ := call(t, read, http.MethodPost, base+api, winter)
	assert.Equal(t, http.StatusForbidden, code)
	code, _ = call(t, write, http.MethodGet, base+api, "")
	assert.Equal(t, http.StatusForbidden, code)
	code, _ = call(t, write, http.MethodPost, base+api, winter)
	assert.Equal(t, http.StatusCreated, code)
	code, _ = call(t, read, http.MethodGet, base+api, "")
	assert.Equal(t, http.StatusOK, code)
}

// With no issuer configured the API is never open: every path but the probes answers 503, a token
// or not, and the probes stay up so the pod is not restarted for it.
func TestRun_AnswersThe503WhenNoIssuerIsConfigured(t *testing.T) {
	addr, stop, done := startRun(t, "AUTH_ISSUER_URL", "", "AUTH_AUDIENCE", "")
	defer func() {
		stop()
		assert.NoError(t, <-done)
	}()
	base := "http://" + addr
	ops := testIssuer.Token(apiauthtest.Claims{Sub: "ops", Scopes: []string{"promotion:read", "promotion:write"}})

	for _, tok := range []string{"", ops} {
		for _, p := range []string{api, api + "/x", "/nope"} {
			code, body := call(t, tok, http.MethodGet, base+p, "")
			assert.Equal(t, http.StatusServiceUnavailable, code, p)
			assert.Contains(t, body, "AUTH_ISSUER_URL")
		}
		code, _ := call(t, tok, http.MethodPost, base+api, winter)
		assert.Equal(t, http.StatusServiceUnavailable, code)
	}
	code, _ := call(t, "", http.MethodGet, base+"/healthz", "")
	assert.Equal(t, http.StatusOK, code)
}

// The acting user of the audit trigger is the token's subject.
func TestRun_AuditsTheWritesAsTheTokensSubject(t *testing.T) {
	url := newDatabase(t)
	bound := porttest.NewBound()
	orig := listen
	listen = func(a string, h http.Handler) (*httpserver.Server, error) {
		srv, err := orig(a, h)
		if err == nil {
			bound.Record(srv.Addr())
		}
		return srv, err
	}
	defer func() { listen = orig }()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, env(url)) }()
	base := "http://127.0.0.1:" + bound.Wait(t, "http server")
	defer func() {
		cancel()
		assert.NoError(t, <-done)
	}()

	write := testIssuer.Token(apiauthtest.Claims{Sub: "auth0|operator-7", Scopes: []string{"promotion:write"}})
	code, body := call(t, write, http.MethodPost, base+api, winter)
	require.Equal(t, http.StatusCreated, code, body)

	db, err := gorm.Open(gormPostgres.Open(url), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()
	var users []string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'promotions' AND action = 'I'`).Scan(&users).Error)
	assert.Equal(t, []string{"auth0|operator-7"}, users)
}

func TestAPIAuth_IsNilOnlyWhenNeitherSettingIsSet(t *testing.T) {
	authn, err := apiAuth(envOf(nil))
	require.NoError(t, err)
	assert.Nil(t, authn)

	authn, err = apiAuth(envOf(authEnv()))
	require.NoError(t, err)
	assert.NotNil(t, authn)

	_, err = apiAuth(envOf(map[string]string{"AUTH_AUDIENCE": "x"}))
	assert.Error(t, err, "half a configuration is refused, not served open")
}

func TestRun_RefusesToStartWithPartialAuthConfiguration(t *testing.T) {
	for name, vars := range map[string]map[string]string{
		"no issuer":          {"AUTH_ISSUER_URL": ""},
		"no audience":        {"AUTH_AUDIENCE": ""},
		"plain http in prod": {"APP_ENV": "production"},
	} {
		t.Run(name, func(t *testing.T) {
			merged := authEnv()
			merged["DB_URL"] = "postgres://nobody:x@127.0.0.1:1/none?sslmode=disable"
			for k, v := range vars {
				merged[k] = v
			}
			// A database that cannot be reached: the refusal must come before it is opened.
			err := run(context.Background(), envOf(merged))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "AUTH_")
			assert.NotContains(t, err.Error(), "connect", "refused before the database is opened")
		})
	}
}

func TestRun_RejectsMissingOrInvalidConfigurationBeforeConnecting(t *testing.T) {
	err := run(context.Background(), envOf(authEnv()))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "DB_URL")

	err = run(context.Background(), env("postgres://unreachable.invalid/db", "HTTP_PORT", "0"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid HTTP_PORT")
}

func TestRun_FailsWhenTheDatabaseIsUnreachable(t *testing.T) {
	err := run(context.Background(), env("postgres://nobody:x@127.0.0.1:1/none?sslmode=disable"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to database")
}

func TestRun_FailsWhenMigrationsFail(t *testing.T) {
	orig := migrate
	migrate = func(string) error { return errors.New("migration refused") }
	defer func() { migrate = orig }()

	err := run(context.Background(), env(newDatabase(t)))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "migration refused")
}

func TestRun_FailsWhenThePortIsTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)

	err = run(context.Background(), env(newDatabase(t), "HTTP_PORT", port))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to start http server")
}

func setProcessEnv(t *testing.T, dbURL string) {
	t.Setenv("DB_URL", dbURL)
	for k, v := range authEnv() {
		t.Setenv(k, v)
	}
}

func TestMain_StopsOnSIGINT(t *testing.T) {
	setProcessEnv(t, newDatabase(t))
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
	setProcessEnv(t, "")
	code := -1
	orig := exit
	exit = func(c int) { code = c }
	defer func() { exit = orig }()

	main()

	assert.Equal(t, 1, code)
}
