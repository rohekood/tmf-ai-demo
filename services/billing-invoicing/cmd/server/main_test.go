package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	tcrabbit "github.com/testcontainers/testcontainers-go/modules/rabbitmq"
	"github.com/testcontainers/testcontainers-go/wait"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/apiauth"
	"tmf/pkg/apiauth/apiauthtest"
	"tmf/pkg/health"
	"tmf/pkg/outbox"
	"tmf/pkg/porttest"
	"tmf/pkg/rabbitmq"
)

var testDBURL string

// testIssuer is the token issuer the service under test trusts, started by runTests.
var testIssuer *apiauthtest.Issuer

// token mints a token of the test issuer.
func token(sub, customer string, scopes ...string) string {
	return testIssuer.Token(apiauthtest.Claims{Sub: sub, Customer: customer, Scopes: scopes})
}

// operatorToken holds every scope the API checks: the token the helpers send.
func operatorToken() string {
	return token("test-operator", "", "bill:read:any", "billrun:create:any")
}

// brokerURL is the RABBITMQ_URL the tests pass: the test broker, which the consumer connects to;
// newPublisher is replaced by a recording fake (see runTests), so the relay never publishes to it.
var brokerURL string

// testBroker is the container behind brokerURL, which isolatedBroker adds virtual hosts to.
var testBroker *tcrabbit.RabbitMQContainer

var vhostCounter atomic.Int64

// isolated records the tests that already have a virtual host of their own, so a second call (a
// restart inside one test, or startServiceWith after an explicit isolatedBroker) keeps it.
var isolated sync.Map

// isolationActive is set while a test holds a virtual host: brokerURL is one global, so a second
// test isolating at the same time (t.Parallel) would overwrite it and the tests would cross.
var isolationActive atomic.Bool

// guardSequential fails t when another test still holds the isolation flag, and releases it on
// cleanup, so running the TestRun_ tests in parallel fails loudly instead of flaking.
func guardSequential(t testing.TB, active *atomic.Bool) {
	t.Helper()
	if !active.CompareAndSwap(false, true) {
		t.Fatalf("isolatedBroker: another test holds the broker isolation; tests using it must not run in parallel (brokerURL is global)")
		return
	}
	t.Cleanup(func() { active.Store(false) })
}

// isolatedBroker points brokerURL at a virtual host of its own on the test broker for the rest of
// the test, so the queues the service declares there start empty and hold only what this test
// publishes: a message an earlier test or iteration left in the shared queues is out of reach, and
// nothing this test leaves behind reaches the next. The vhost is deleted on cleanup, and a failed
// delete is logged so a leaked vhost is visible. startServiceWith calls it, so every test that
// starts the service is isolated by default; a second call in the same test does nothing.
//
// It rewrites the package-level brokerURL (which the publisher stand-in and envWith read), so it is
// NOT safe under t.Parallel: the TestRun_ tests must stay sequential until the URL is passed to the
// service explicitly instead of through that global.
func isolatedBroker(t *testing.T) {
	t.Helper()
	if _, done := isolated.LoadOrStore(t, true); done {
		return
	}
	t.Cleanup(func() { isolated.Delete(t) })
	guardSequential(t, &isolationActive)
	ctx := context.Background()
	vhost := fmt.Sprintf("t%d-%d", vhostCounter.Add(1), time.Now().UnixNano())
	for _, cmd := range [][]string{
		{"rabbitmqctl", "add_vhost", vhost},
		{"rabbitmqctl", "set_permissions", "-p", vhost, "guest", ".*", ".*", ".*"},
	} {
		code, out, err := testBroker.Exec(ctx, cmd)
		require.NoError(t, err)
		if code != 0 {
			b, _ := io.ReadAll(out)
			require.FailNowf(t, "rabbitmqctl failed", "%v: %s", cmd, b)
		}
	}
	old := brokerURL
	brokerURL = strings.TrimRight(old, "/") + "/" + vhost // the publisher stand-in accepts the URL the service was given
	t.Cleanup(func() {
		brokerURL = old
		code, out, err := testBroker.Exec(ctx, []string{"rabbitmqctl", "delete_vhost", vhost})
		if err != nil || code != 0 {
			var b []byte
			if out != nil {
				b, _ = io.ReadAll(out)
			}
			t.Logf("leaked rabbitmq vhost %q: delete_vhost exit %d, err %v: %s", vhost, code, err, b)
		}
	})
}

// sent is one event the fake publisher received.
type sent struct {
	Exchange, Key, Body string
}

// fakePublisher records what the relay publishes; it stands in for the broker.
type fakePublisher struct {
	mu     sync.Mutex
	events []sent
}

func (f *fakePublisher) Publish(_ context.Context, exchange, key string, body any) error {
	raw, _ := json.Marshal(body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, sent{Exchange: exchange, Key: key, Body: string(raw)})
	return nil
}
func (f *fakePublisher) PublishToQueue(context.Context, string, string, any) error { return nil }
func (f *fakePublisher) DeclareTopicExchange(string, bool, bool, bool, bool) error { return nil }
func (f *fakePublisher) Close() error                                              { return nil }

func (f *fakePublisher) snapshot() []sent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sent(nil), f.events...)
}

// realNewPublisher is the service's own constructor, kept for the test of its failure.
var realNewPublisher func(string) (rabbitmq.Publisher, error)

// testPublisher is the broker stand-in of every test that does not swap its own.
var testPublisher = &fakePublisher{}

func TestMain(m *testing.M) {
	if err := requireRyukEnabled(os.Getenv("TESTCONTAINERS_RYUK_DISABLED")); err != nil {
		log.Printf("FAIL: %v", err)
		os.Exit(1)
	}
	os.Exit(runTests(m))
}

// runTests starts the database and runs the tests; the container is terminated by a defer.
func runTests(m *testing.M) int {
	ctx := context.Background()
	deadline := time.Now().Add(containerStartBudget)
	pgContainer, err := startContainer[postgres.PostgresContainer](ctx, deadline, runPostgres)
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

	rmqContainer, err := startContainer[tcrabbit.RabbitMQContainer](ctx, deadline, runRabbitMQ)
	testBroker = rmqContainer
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
		brokerURL = amqpURL
		if readyErr := awaitBroker(brokerURL, brokerReadyTimeout); readyErr != nil {
			log.Printf("RabbitMQ container started but the broker is not ready: %v", readyErr)
			brokerURL = ""
		}
	}
	if testDBURL == "" || brokerURL == "" {
		log.Print("Failed to initialize testcontainers: DB or RabbitMQ URL is empty")
		return 1
	}

	var stopIssuer func()
	testIssuer, stopIssuer = apiauthtest.Start()
	defer stopIssuer()

	defaultPort = testProbePort
	listen = kernelAssignedPort(listen)
	realNewPublisher = newPublisher
	newPublisher = func(url string) (rabbitmq.Publisher, error) {
		if url != brokerURL {
			return nil, fmt.Errorf("unexpected broker url %q", url)
		}
		return testPublisher, nil
	}
	return m.Run()
}

// runPostgres is the real Postgres start of runTests. It is a named function so a test can prove
// it runs under the ctx it is given (the attempt context that carries the budget deadline).
func runPostgres(ctx context.Context, timeout time.Duration) (*postgres.PostgresContainer, error) {
	return postgres.Run(ctx,
		"postgres:15",
		postgres.WithDatabase("invoicing_db"),
		postgres.WithUsername("testuser"),
		postgres.WithPassword("testpass"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).WithStartupTimeout(timeout)),
	)
}

// runRabbitMQ is the real RabbitMQ start of runTests; see runPostgres.
func runRabbitMQ(ctx context.Context, timeout time.Duration) (*tcrabbit.RabbitMQContainer, error) {
	return tcrabbit.Run(ctx, "rabbitmq:3.12-management-alpine",
		testcontainers.WithWaitStrategy(
			wait.ForLog("Server startup complete").WithStartupTimeout(timeout)))
}

// containerAttemptTimeout is how long one start attempt may wait for a test container to become
// ready: well beyond the defaults, because a loaded host has been seen to miss them (RabbitMQ
// "Server startup complete").
const containerAttemptTimeout = 2 * time.Minute

// containerStartBudget is the total time Postgres and RabbitMQ together may spend starting, retry
// included. It sits well inside the 9m go test timeout, so a hung start fails with the container
// error instead of a package timeout.
const containerStartBudget = 5 * time.Minute

// startContainer runs start with a per-attempt timeout (containerAttemptTimeout, capped by what is
// left before deadline), and once more after terminating the half-started container if the first
// attempt failed, so one slow start on a loaded host does not fail the whole package. It gives up
// with the last error when the deadline has passed; each attempt runs under a context with that
// deadline, so a hung image pull cannot outlast it.
//
// Leak analysis (testcontainers-go v0.45.0): when the deadline fires after the container is created,
// Run returns the created container together with the error (generic.go, docker.go CreateContainer
// and GenericContainer return it on a start or reaper failure), so the Terminate calls here and in
// runTests reap it, using the outer ctx, which the attempt deadline does not cancel. When it fires
// inside the Docker create API call itself, Run returns a nil container even if the daemon went on to
// create it, so its id is unknown here and nothing can terminate it. The backstop for that window is
// Ryuk (testcontainers' reaper container), which removes every container of the session when the
// test process exits; this test setup must therefore keep Ryuk enabled
// (no TESTCONTAINERS_RYUK_DISABLED).
func startContainer[T any, C interface {
	*T
	Terminate(context.Context, ...testcontainers.TerminateOption) error
}](ctx context.Context, deadline time.Time, start func(ctx context.Context, timeout time.Duration) (C, error)) (C, error) {
	attempt := func() (C, error) {
		left := time.Until(deadline)
		if left <= 0 {
			return nil, errors.New("container start budget exhausted")
		}
		// The attempt context carries the deadline, so the budget is a hard cap that also covers
		// the image pull and the container create, not only the wait strategy.
		attemptCtx, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()
		return start(attemptCtx, min(containerAttemptTimeout, left))
	}
	c, err := attempt()
	if err == nil {
		return c, nil
	}
	log.Printf("container start failed, retrying once: %v", err)
	if c != nil {
		_ = c.Terminate(ctx)
	}
	return attempt()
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

// boundPort makes the next run report the port its server bound; the returned func waits for it.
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

func envWith(overrides map[string]string) func(string) string {
	base := map[string]string{"DB_URL": testDBURL, "RATING_URL": "http://rating.invalid:8080", "RABBITMQ_URL": brokerURL,
		"ACCOUNT_PAYMENT_URL": "http://account-payment.invalid:8080",
		"AUTH_ISSUER_URL":     testIssuer.URL, "AUTH_AUDIENCE": apiauthtest.Audience,
		"AUTH_TOKEN_URL": testIssuer.URL + "token", "RATING_CLIENT_ID": "billing-invoicing", "RATING_CLIENT_SECRET": "s3cret",
		"ACCOUNT_PAYMENT_CLIENT_ID": "billing-invoicing-collect", "ACCOUNT_PAYMENT_CLIENT_SECRET": "s3cret2",
		// The worker that charges bills looks again every hour: a test that is about something else
		// sees no pass but the one at start (nothing is due then). The collection tests shorten it.
		"BILL_COLLECTION_INTERVAL": "1h"}
	return func(k string) string {
		if v, ok := overrides[k]; ok {
			return v
		}
		return base[k]
	}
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
	return strings.Replace(testDBURL, "/invoicing_db?", "/"+name+"?", 1)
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
	assert.EqualError(t, err, "RATING_URL environment variable is required")

	for _, bad := range []string{"rating:8080", "ftp://rating", "http://", "http://[::1"} {
		err = run(context.Background(), envWith(map[string]string{"RATING_URL": bad}))
		assert.EqualError(t, err, "RATING_URL must be an http(s) URL", bad)
		err = run(context.Background(), envWith(map[string]string{"ACCOUNT_PAYMENT_URL": bad}))
		assert.EqualError(t, err, "ACCOUNT_PAYMENT_URL must be an http(s) URL", bad)
	}
	err = run(context.Background(), envWith(map[string]string{"ACCOUNT_PAYMENT_URL": ""}))
	assert.EqualError(t, err, "ACCOUNT_PAYMENT_URL environment variable is required")

	err = run(context.Background(), envWith(map[string]string{"HTTP_PORT": "0"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid HTTP_PORT")

	err = run(context.Background(), envWith(map[string]string{"RABBITMQ_URL": ""}))
	assert.EqualError(t, err, "RABBITMQ_URL environment variable is required")

	err = run(context.Background(), envWith(map[string]string{"BILLING_INVOICING_OUTBOX_RETENTION": "soon"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "BILLING_INVOICING_OUTBOX_RETENTION")
}

func TestRun_FailsWhenThePublisherCannotBeCreated(t *testing.T) {
	orig := newPublisher
	newPublisher = func(string) (rabbitmq.Publisher, error) { return nil, errors.New("broker refused") }
	defer func() { newPublisher = orig }()

	err := run(context.Background(), envWith(map[string]string{"DB_URL": newDatabase(t, "inv_pub")}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create publisher")
	assert.Contains(t, err.Error(), "broker refused")
}

func TestNewPublisher_FailsWhenTheBrokerIsUnreachable(t *testing.T) {
	// The real constructor, not the test stand-in: it must refuse an unreachable broker.
	_, err := realNewPublisher("amqp://guest:guest@127.0.0.1:1/")
	assert.Error(t, err)
}

func TestRun_StartsTheOutboxPruner(t *testing.T) {
	ran := make(chan struct{}, 1)
	orig, origInterval := runOutboxPruner, outboxPruneInterval
	runOutboxPruner = func(ctx context.Context, p *outbox.Pruner) { ran <- struct{}{}; <-ctx.Done() }
	defer func() { runOutboxPruner, outboxPruneInterval = orig, origInterval }()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"HTTP_PORT": testProbePort, "DB_URL": newDatabase(t, "inv_prune")}))
	}()
	select {
	case <-ran:
	case <-time.After(30 * time.Second):
		t.Fatal("the pruner was not started")
	}
	cancel()
	assert.NoError(t, <-done)
}

func TestRun_BadDatabaseURL(t *testing.T) {
	err := run(context.Background(), envWith(map[string]string{"DB_URL": "postgres://u:p@localhost:5432/d?sslmode=bogus&connect_timeout=1"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to database")
}

func TestRun_FailsWhenTheMigrationFails(t *testing.T) {
	origMigrate := migrate
	defer func() { migrate = origMigrate }()
	migrate = func(string) error { return errors.New("migration refused") }

	err := run(context.Background(), envWith(nil))

	assert.EqualError(t, err, "migration refused")
}

func TestRun_FailsWhenTheHTTPPortIsTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)

	err = run(context.Background(), envWith(map[string]string{"HTTP_PORT": port, "DB_URL": newDatabase(t, "inv_port")}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to start http server")
}

func TestRun_ServesProbesAndShutsDown(t *testing.T) {
	port := boundPort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"HTTP_PORT": testProbePort, "DB_URL": newDatabase(t, "inv_probe")}))
	}()
	p := port()

	waitStatus(t, p, "/healthz", http.StatusOK)
	waitStatus(t, p, "/readyz", http.StatusOK)
	cancel()
	require.NoError(t, <-done)
}

func TestMain_RunsUntilSignalled(t *testing.T) {
	t.Setenv("DB_URL", newDatabase(t, "inv_main"))
	t.Setenv("RATING_URL", "http://rating.invalid:8080")
	t.Setenv("ACCOUNT_PAYMENT_URL", "http://account-payment.invalid:8080")
	t.Setenv("RABBITMQ_URL", brokerURL)
	t.Setenv("AUTH_ISSUER_URL", testIssuer.URL)
	t.Setenv("AUTH_AUDIENCE", apiauthtest.Audience)
	t.Setenv("AUTH_TOKEN_URL", testIssuer.URL+"token")
	t.Setenv("RATING_CLIENT_ID", "billing-invoicing")
	t.Setenv("ACCOUNT_PAYMENT_CLIENT_ID", "billing-invoicing-collect")
	t.Setenv("HTTP_PORT", testProbePort)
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

// fakeRating serves Rating's appliedCustomerBillingRate API for the customers it holds.
type fakeRating struct {
	mu      sync.Mutex
	charges map[string][]map[string]any
	down    bool
	// refused counts the requests answered 401, calls the charge reads served.
	refused, calls int
}

// served returns how many requests were refused and how many charge reads were served.
func (f *fakeRating) served() (refused, calls int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refused, f.calls
}

func (f *fakeRating) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	// Like the real Rating: a valid bearer token with the read-any scope, or nothing.
	authn, _ := apiauth.New(testIssuer.Config())
	p, err := authn.Authenticate(r.Context(), strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if err != nil || !p.HasScope("charge:read:any") {
		f.refused++
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	f.calls++
	list := f.charges[r.URL.Query().Get("billingAccount.id")]
	if chargesRead != nil {
		chargesRead(r.URL.Query().Get("billingAccount.id"), list)
	}
	w.Header().Set("X-Total-Count", fmt.Sprint(len(list)))
	_ = json.NewEncoder(w).Encode(append([]map[string]any{}, list...))
}

// ratedCharge is a charge as Rating's API shows it.
func ratedCharge(typ string, at time.Time, net, tax float64, rate any, orderID, item string) map[string]any {
	applied := map[string]any{"taxAmount": map[string]any{"unit": "EUR", "value": tax}}
	if rate != nil {
		applied["taxRate"] = rate
	}
	return map[string]any{
		"id": uuid.NewString(), "type": typ, "date": at.Format(time.RFC3339), "isBilled": false,
		"description":       "order " + orderID + " item " + item,
		"taxExcludedAmount": map[string]any{"unit": "EUR", "value": net},
		"taxIncludedAmount": map[string]any{"unit": "EUR", "value": float64(int64((net+tax)*100+0.5)) / 100},
		"appliedTax":        []any{applied},
		"characteristic": []map[string]string{
			{"name": "orderId", "value": orderID}, {"name": "itemId", "value": item},
			{"name": "offeringId", "value": "off-1"}, {"name": "quantity", "value": "2"},
		},
		"@type": "AppliedCustomerBillingRate",
	}
}

type api struct {
	t    *testing.T
	base string
}

func (a api) do(method, path, body string) (int, http.Header, []byte) {
	a.t.Helper()
	return a.doAs(operatorToken(), method, path, body)
}

// doAs sends the request with the bearer token tok (none when empty), and a forged X-User-ID.
func (a api) doAs(tok, method, path, body string) (int, http.Header, []byte) {
	a.t.Helper()
	req, err := http.NewRequest(method, a.base+path, strings.NewReader(body))
	require.NoError(a.t, err)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	req.Header.Set("X-User-ID", "mallory")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(a.t, err)
	defer func() { _ = resp.Body.Close() }()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp.StatusCode, resp.Header, buf.Bytes()
}

func (a api) run(account, period string) (int, map[string]any) {
	a.t.Helper()
	body := fmt.Sprintf(`{"billingAccount":{"id":%q},"period":%q}`, account, period)
	code, _, raw := a.do(http.MethodPost, "/tmf-api/customerBillManagement/v4/billRun", body)
	var out map[string]any
	require.NoError(a.t, json.Unmarshal(raw, &out), string(raw))
	return code, out
}

// fakeAccountPayment stands in for Account Payment's billingAccount and payment APIs.
type fakeAccountPayment struct {
	mu sync.Mutex
	// accounts maps a customer id to the uuid of its billing account, payments the account uuid to
	// its payments as the API shows them.
	accounts map[string]string
	payments map[string][]map[string]any
	down     bool
	calls    int
}

func (f *fakeAccountPayment) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.down {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	out := []map[string]any{}
	switch r.URL.Path {
	case "/tmf-api/accountManagement/v4/billingAccount":
		if id, ok := f.accounts[r.URL.Query().Get("relatedParty.id")]; ok {
			out = append(out, map[string]any{"id": id, "state": "active"})
		}
	case "/tmf-api/paymentManagement/v4/payment":
		if r.URL.Query().Get("offset") == "0" {
			out = append(out, f.payments[r.URL.Query().Get("account.id")]...)
		}
	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}
	_ = json.NewEncoder(w).Encode(out)
}

// add gives the customer's account (made on first use) the payment.
func (f *fakeAccountPayment) add(customer string, p map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.accounts == nil {
		f.accounts, f.payments = map[string]string{}, map[string][]map[string]any{}
	}
	id, ok := f.accounts[customer]
	if !ok {
		id = uuid.NewString()
		f.accounts[customer] = id
	}
	f.payments[id] = append(f.payments[id], p)
}

// payment is a payment as Account Payment's API shows it; bill is the customer bill it names ("" for
// none).
func payment(saga, status string, amount float64, bill string) map[string]any {
	p := map[string]any{
		"id": uuid.NewString(), "correlatorId": saga, "status": status, "@type": "Payment",
		"amount": map[string]any{"unit": "EUR", "value": amount},
	}
	if bill != "" {
		p["paymentItem"] = []map[string]any{{"item": map[string]any{"id": bill, "@referredType": "CustomerBill"}}}
	}
	return p
}

// chargesRead is called with the charges a read of Rating served, so a test that does not care how
// its orders were paid can have every order of those charges paid in full (see payEveryOrder).
var chargesRead func(account string, charges []map[string]any)

// payEveryOrder makes the service under test (on the database at dbURL, with the Account Payment
// stand-in ap) see every order of the charges Rating serves as completed and paid at checkout in
// full: the order's saga is recorded as the consumer of evt.order.management.completed would, and a
// captured checkout payment far above any charge is on the customer's account. It returns when the
// test ends.
func payEveryOrder(t *testing.T, dbURL string, ap *fakeAccountPayment) {
	t.Helper()
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	seen := map[string]bool{}
	var mu sync.Mutex
	chargesRead = func(account string, charges []map[string]any) {
		mu.Lock()
		defer mu.Unlock()
		for _, c := range charges {
			for _, ch := range c["characteristic"].([]map[string]string) {
				if ch["name"] != "orderId" || seen[account+"/"+ch["value"]] {
					continue
				}
				seen[account+"/"+ch["value"]] = true
				saga := "saga-" + ch["value"]
				ap.add(account, payment(saga, "done", 999999, ""))
				require.NoError(t, db.Exec(`INSERT INTO order_sagas (order_id, billing_account_id, saga_id) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`,
					ch["value"], account, saga).Error)
			}
		}
	}
	t.Cleanup(func() {
		chargesRead = nil
		_ = sqlDB.Close()
	})
}

func startService(t *testing.T, ratingURL string) api {
	t.Helper()
	return startServiceOn(t, ratingURL, newDatabase(t, "inv_e2e"))
}

// startServiceOn starts the service on the database at dbURL.
func startServiceOn(t *testing.T, ratingURL, dbURL string) api {
	t.Helper()
	return startServiceWith(t, dbURL, map[string]string{"RATING_URL": ratingURL})
}

// startServiceWith starts the service on the database at dbURL with the environment overrides.
func startServiceWith(t *testing.T, dbURL string, env map[string]string) api {
	t.Helper()
	isolatedBroker(t)
	port := boundPort(t)
	if env["ACCOUNT_PAYMENT_URL"] == "" {
		ap := &fakeAccountPayment{}
		srv := httptest.NewServer(ap)
		t.Cleanup(srv.Close)
		env["ACCOUNT_PAYMENT_URL"] = srv.URL
		payEveryOrder(t, dbURL, ap)
	}
	env["HTTP_PORT"], env["DB_URL"] = testProbePort, dbURL
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(env))
	}()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})
	return api{t: t, base: "http://127.0.0.1:" + port()}
}

// billEvents is what the fake broker received for the bill.
func billEvents(billID string) []sent {
	var out []sent
	for _, e := range testPublisher.snapshot() {
		if strings.Contains(e.Body, billID) {
			out = append(out, e)
		}
	}
	return out
}

// TestRun_EndToEnd drives the real wiring against a Rating stand-in: a bill run turns the rated
// charges (recurring lines and the one-time fee, each with its own VAT) into a CustomerBill, an
// unknown VAT rate is held back and reported, and a re-run bills nothing new.
func TestRun_EndToEnd(t *testing.T) {
	now := time.Now().UTC()
	rating := &fakeRating{charges: map[string][]map[string]any{"c1": {
		ratedCharge("recurring", now.Add(-time.Minute), 99.98, 20.00, 0.2, "o1", "i1"),
		ratedCharge("oneTime", now.Add(-time.Minute), 198.00, 19.80, 0.1, "o1", "i1"),
		ratedCharge("recurring", now.Add(-2*time.Minute), 10.00, 2.00, 0.2, "o2", "i1"),
		ratedCharge("recurring", now.Add(-time.Hour), 50.00, 0, nil, "o3", "i1"),
	}}}
	rs := httptest.NewServer(rating)
	defer rs.Close()
	a := startService(t, rs.URL)

	code, run1 := a.run("c1", "")
	require.Equal(t, http.StatusCreated, code, run1)
	assert.Equal(t, "created", run1["state"])
	bills := run1["customerBill"].([]any)
	require.Len(t, bills, 1)
	bill := bills[0].(map[string]any)
	assert.Equal(t, map[string]any{"unit": "EUR", "value": 307.98}, bill["taxExcludedAmount"])
	assert.Equal(t, map[string]any{"unit": "EUR", "value": 349.78}, bill["taxIncludedAmount"])
	lines := bill["appliedCustomerBillingRate"].([]any)
	require.Len(t, lines, 3, "the charge with an unknown VAT rate is not on the bill")
	types := map[string]int{}
	for _, l := range lines {
		types[l.(map[string]any)["type"].(string)]++
	}
	assert.Equal(t, map[string]int{"recurring": 2, "oneTime": 1}, types, "the install fee is a line of its own")
	taxItems := bill["taxItem"].([]any)
	require.Len(t, taxItems, 2)
	assert.Equal(t, 0.1, taxItems[0].(map[string]any)["taxRate"])
	assert.Equal(t, 0.2, taxItems[1].(map[string]any)["taxRate"])
	held := run1["heldCharge"].([]any)
	require.Len(t, held, 1)
	assert.Equal(t, "taxRateUnknown", held[0].(map[string]any)["reason"])

	// The relay publishes the bill's event, once, to the billing exchange.
	billID := bill["id"].(string)
	require.Eventually(t, func() bool { return len(billEvents(billID)) == 1 }, 30*time.Second, 20*time.Millisecond)
	ev := billEvents(billID)[0]
	assert.Equal(t, "ex.domain.billing", ev.Exchange)
	assert.Equal(t, "evt.bill.issued", ev.Key)
	assert.JSONEq(t, `{"billId":"`+billID+`","billingAccountId":"c1","customerId":"c1","period":"`+run1["period"].(string)+`",
		"currency":"EUR","gross":"349.78","amountDue":"217.80","creditBalance":"0.00","billDate":"`+bill["billDate"].(string)+`"}`, ev.Body)

	// The same period again: the existing bill, nothing new.
	code, run2 := a.run("c1", "")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "alreadyBilled", run2["state"])
	assert.Equal(t, bill["id"], run2["customerBill"].([]any)[0].(map[string]any)["id"])
	time.Sleep(2500 * time.Millisecond) // two relay polls: a re-run recorded no second event
	assert.Len(t, billEvents(billID), 1, "a re-run announces nothing")

	// A month that has not begun cannot be billed.
	next := now.AddDate(0, 1, 0).Format("2006-01")
	code, _ = a.run("c1", next)
	assert.Equal(t, http.StatusBadRequest, code, "a month that has not begun is refused")

	code, _, raw := a.do(http.MethodGet, "/tmf-api/customerBillManagement/v4/customerBill?billingAccount.id=c1", "")
	require.Equal(t, http.StatusOK, code)
	var list []map[string]any
	require.NoError(t, json.Unmarshal(raw, &list))
	require.Len(t, list, 1)
	code, _, raw = a.do(http.MethodGet, bill["href"].(string), "")
	require.Equal(t, http.StatusOK, code)
	var one map[string]any
	require.NoError(t, json.Unmarshal(raw, &one))
	assert.Equal(t, bill, one)

	// An account without charges has nothing to bill; an unreadable Rating bills nothing.
	code, empty := a.run("nobody", "")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "nothingToBill", empty["state"])
	rating.mu.Lock()
	rating.down = true
	rating.mu.Unlock()
	code, _ = a.run("c1", "")
	assert.Equal(t, http.StatusBadGateway, code)
}

// TestRun_ConcurrentRunsBillEveryChargeOnce races bill runs of one account, for the same period and
// for two different periods (a charge of the earlier month is eligible for both): each period gets
// exactly one set of bills and every charge is on exactly one bill.
func TestRun_ConcurrentRunsBillEveryChargeOnce(t *testing.T) {
	now := time.Now().UTC()
	thisMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	lastMonth := thisMonth.AddDate(0, -1, 0)
	var charges []map[string]any
	for i := 0; i < 12; i++ {
		charges = append(charges, ratedCharge("recurring", lastMonth.Add(time.Duration(i+1)*time.Hour), 10, 2, 0.2, "old", fmt.Sprint("i", i)))
	}
	charges = append(charges, ratedCharge("recurring", now.Add(-time.Second), 10, 2, 0.2, "new", "i1"))
	rating := &fakeRating{charges: map[string][]map[string]any{"c1": charges}}
	rs := httptest.NewServer(rating)
	defer rs.Close()
	a := startService(t, rs.URL)

	type outcome struct {
		code   int
		period string
		out    map[string]any
	}
	results := make(chan outcome, 8)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		period := []string{lastMonth.Format("2006-01"), thisMonth.Format("2006-01")}[i%2]
		go func() {
			defer wg.Done()
			code, out := a.run("c1", period)
			results <- outcome{code, period, out}
		}()
	}
	wg.Wait()
	close(results)

	created := map[string]int{}
	for r := range results {
		require.Contains(t, []int{http.StatusOK, http.StatusCreated}, r.code, r.out)
		if r.code == http.StatusCreated {
			created[r.period]++
		}
	}
	assert.LessOrEqual(t, created[lastMonth.Format("2006-01")], 1, "one run creates the bills of a period")
	assert.LessOrEqual(t, created[thisMonth.Format("2006-01")], 1)

	_, _, raw := a.do(http.MethodGet, "/tmf-api/customerBillManagement/v4/customerBill?billingAccount.id=c1", "")
	var bills []struct {
		Lines []struct {
			ID string `json:"id"`
		} `json:"appliedCustomerBillingRate"`
	}
	require.NoError(t, json.Unmarshal(raw, &bills))
	seen := map[string]int{}
	for _, b := range bills {
		for _, l := range b.Lines {
			seen[l.ID]++
		}
	}
	assert.Len(t, seen, 13, "every charge is billed")
	for id, n := range seen {
		assert.Equal(t, 1, n, "charge %s is on %d bills", id, n)
	}
}

func TestRun_RabbitDialFails(t *testing.T) {
	orig := dialRabbit
	dialRabbit = func(string) (*amqp.Connection, error) { return nil, errors.New("broker down") }
	defer func() { dialRabbit = orig }()

	err := run(context.Background(), envWith(map[string]string{"DB_URL": newDatabase(t, "inv_dial")}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to RabbitMQ")
}

// fakeConsumer refuses the subscription to the routing key failOn.
type fakeConsumer struct{ failOn string }

func (f fakeConsumer) Subscribe(key string, _ rabbitmq.ConsumerHandler) error {
	if key == f.failOn {
		return errors.New("bind refused")
	}
	return nil
}
func (fakeConsumer) Close() error { return nil }

func TestRun_ConsumerFailures(t *testing.T) {
	t.Run("create consumer", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error) {
			return nil, errors.New("channel refused")
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), envWith(map[string]string{"DB_URL": newDatabase(t, "inv_cons")}))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.billing.invoicing")
	})
	t.Run("subscribe", func(t *testing.T) {
		orig := newConsumerFunc
		defer func() { newConsumerFunc = orig }()
		for _, key := range []string{rabbitmq.EvtOrderManagementTerminationRequested, rabbitmq.EvtOrderManagementCompleted, rabbitmq.EvtPaymentRefunded} {
			newConsumerFunc = func(*amqp.Connection, string, string, ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error) {
				return fakeConsumer{failOn: key}, nil
			}

			err := run(context.Background(), envWith(map[string]string{"DB_URL": newDatabase(t, "inv_sub")}))

			require.Error(t, err)
			assert.Contains(t, err.Error(), "failed to subscribe q.billing.invoicing to "+key)
		}
	})
}

// TestRun_HoldsBackTheChargesOfAProductTheBrokerSaysEnded drives the consumer through the broker:
// the termination event of a delete order is recorded, and the next bill run holds back the charge of
// that product rated at or after its end (reason productTerminated) while the used period and the
// other products are billed. A redelivery changes nothing, and an event that can never be processed
// is dead-lettered, not retried.
func TestRun_HoldsBackTheChargesOfAProductTheBrokerSaysEnded(t *testing.T) {
	now := time.Now().UTC()
	rating := &fakeRating{charges: map[string][]map[string]any{"c1": {
		ratedCharge("recurring", now.Add(-time.Hour), 10.00, 2.00, 0.2, "po-1", "i1"),   // the used period
		ratedCharge("recurring", now.Add(-time.Minute), 10.00, 2.00, 0.2, "po-1", "i1"), // after the end
		ratedCharge("recurring", now.Add(-time.Minute), 20.00, 4.00, 0.2, "po-1", "i2"), // another item
		ratedCharge("recurring", now.Add(-time.Minute), 30.00, 6.00, 0.2, "po-2", "i1"), // another order
	}}}
	rs := httptest.NewServer(rating)
	defer rs.Close()
	dbURL := newDatabase(t, "inv_term")
	a := startServiceOn(t, rs.URL, dbURL)

	conn, err := amqp.Dial(brokerURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclare("ex.domain.order", "topic", true, false, false, false, nil))
	publish := func(body string) {
		t.Helper()
		require.NoError(t, ch.PublishWithContext(context.Background(), "ex.domain.order", rabbitmq.EvtOrderManagementTerminationRequested, false, false,
			amqp.Publishing{ContentType: "application/json", Body: []byte(body)}))
	}
	event := fmt.Sprintf(`{"sagaId":"s","orderId":"term-1","customerId":"c1","terminationDate":%q,
		"items":[{"id":"1","action":"delete","originalOrderId":"po-1","originalItemId":"i1"}]}`, now.Add(-30*time.Minute).Format(time.RFC3339))
	publish(event)
	publish(event)
	publish(`{"orderId":"term-bad","customerId":"c1","terminationDate":"` + now.Format(time.RFC3339) + `","items":[]}`)
	publish("not json")

	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()
	recorded := func() int64 {
		var n int64
		_ = db.Raw(`SELECT count(*) FROM terminated_items WHERE billing_account_id = 'c1' AND order_id = 'po-1' AND item_key = 'i1' AND termination_order_id = 'term-1'`).Scan(&n).Error
		return n
	}
	require.Eventually(t, func() bool { return recorded() == 1 }, 30*time.Second, 100*time.Millisecond, "the end of the product must be recorded once")

	dead := func() int {
		c, err := conn.Channel()
		if err != nil {
			return -1
		}
		defer func() { _ = c.Close() }()
		q, err := c.QueueDeclarePassive("q.billing.invoicing.dlq", true, false, false, false, nil)
		if err != nil {
			return -1
		}
		return q.Messages
	}
	require.Eventually(t, func() bool { return dead() == 2 }, 30*time.Second, 100*time.Millisecond, "an invalid event and a non-JSON one are dead-lettered")

	code, out := a.run("c1", "")
	require.Equal(t, http.StatusCreated, code, out)
	held := out["heldCharge"].([]any)
	require.Len(t, held, 1)
	assert.Equal(t, "productTerminated", held[0].(map[string]any)["reason"])
	bill := out["customerBill"].([]any)[0].(map[string]any)
	lines := bill["appliedCustomerBillingRate"].([]any)
	assert.Len(t, lines, 4, "the used period and the other items are billed, and the unused days of the ended item are credited")
	assert.Equal(t, "credit", lines[3].(map[string]any)["type"], "the credit follows the charges")
	assert.Equal(t, int64(1), recorded(), "the redelivery changed nothing")
	var notes int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM credit_notes WHERE billing_account_id = 'c1'`).Scan(&notes).Error)
	assert.Equal(t, int64(1), notes, "the redelivery credited nothing twice")
}

// TestRun_ResumesConsumingAfterBrokerConnectionLoss: when the broker drops the connection the
// service reports not ready (liveness stays up), reconnects and consumes again.
func TestRun_ResumesConsumingAfterBrokerConnectionLoss(t *testing.T) {
	ctx := context.Background()
	rmq, err := tcrabbit.Run(ctx, "rabbitmq:3.12-management-alpine")
	require.NoError(t, err)
	t.Cleanup(func() { _ = rmq.Terminate(ctx) })
	url, err := rmq.AmqpURL(ctx)
	require.NoError(t, err)
	require.NoError(t, awaitBroker(url, brokerReadyTimeout), "rabbitmq container started but the broker is not ready")

	oldDelay := rabbitRetryDelay
	rabbitRetryDelay = 750 * time.Millisecond
	t.Cleanup(func() { rabbitRetryDelay = oldDelay })
	oldURL := brokerURL
	brokerURL = url // the publisher stand-in accepts the URL the service was given
	t.Cleanup(func() { brokerURL = oldURL })
	port := boundPort(t)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(runCtx, envWith(map[string]string{
			"DB_URL": newDatabase(t, "inv_loss"), "RABBITMQ_URL": url, "HTTP_PORT": testProbePort,
		}))
	}()
	p := port()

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
		q, err := ch.QueueDeclarePassive("q.billing.invoicing", true, false, false, false, nil)
		if err != nil {
			return -1
		}
		_ = ch.Close()
		return q.Consumers
	}
	waitConsumers := func() {
		t.Helper()
		require.Eventually(t, func() bool { return consumers() == 1 }, 60*time.Second, 200*time.Millisecond,
			"the billing queue must have a consumer")
	}

	waitConsumers()
	waitStatus(t, p, "/readyz", http.StatusOK)

	code, _, err := rmq.Exec(ctx, []string{"rabbitmqctl", "close_all_connections", "test"})
	require.NoError(t, err)
	require.Equal(t, 0, code)

	waitStatus(t, p, "/readyz", http.StatusServiceUnavailable)
	assert.Equal(t, http.StatusOK, status(p, "/healthz"), "a broker outage must not make the orchestrator kill the pod")
	waitConsumers()
	waitStatus(t, p, "/readyz", http.StatusOK)

	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("run did not stop after the context was cancelled")
	}
}

// creditScenario is a product sold on 2026-12-10 08:00 UTC (net 10.00, VAT 2.00 at 20%, the period
// 2026-12-10 to 2027-01-10 of 31 days) and ended on 2026-12-20 12:00 UTC: the day of the end is
// used, so 20 days are unused: net 10.00 x 20/31 = 6.45, VAT 1.29 at the rate of the charge.
func creditScenario(account string) (map[string]any, string) {
	charge := ratedCharge("recurring", time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC), 10.00, 2.00, 0.2, "po-1", "i1")
	event := fmt.Sprintf(`{"sagaId":"s","orderId":"term-1","customerId":%q,"terminationDate":"2026-12-20T12:00:00Z",
		"items":[{"id":"1","action":"delete","originalOrderId":"po-1","originalItemId":"i1"}]}`, account)
	return charge, event
}

func publishTermination(t *testing.T, body string) {
	t.Helper()
	conn, err := amqp.Dial(brokerURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclare("ex.domain.order", "topic", true, false, false, false, nil))
	require.NoError(t, ch.PublishWithContext(context.Background(), "ex.domain.order", rabbitmq.EvtOrderManagementTerminationRequested, false, false,
		amqp.Publishing{ContentType: "application/json", Body: []byte(body)}))
}

func (a api) creditNotes(account string) []map[string]any {
	a.t.Helper()
	code, _, raw := a.do(http.MethodGet, "/tmf-api/customerBillManagement/v4/creditNote?billingAccount.id="+account, "")
	require.Equal(a.t, http.StatusOK, code, string(raw))
	var list []map[string]any
	require.NoError(a.t, json.Unmarshal(raw, &list))
	return list
}

func money(unit string, v float64) map[string]any { return map[string]any{"unit": unit, "value": v} }

// TestRun_ACreditIsMadeFromTheTerminationEventAndAppliedToTheNextBill drives the whole path with the
// real broker, database and HTTP API: the termination event makes one credit note for the unused
// days (a redelivery makes no second one), the bill run carries it as a negative line with the VAT
// reversed at the charge's rate, the bill announces the credit balance, and the credit is not
// applied twice.
func TestRun_ACreditIsMadeFromTheTerminationEventAndAppliedToTheNextBill(t *testing.T) {
	charge, event := creditScenario("c1")
	rs := httptest.NewServer(&fakeRating{charges: map[string][]map[string]any{"c1": {charge}}})
	defer rs.Close()
	a := startService(t, rs.URL)

	publishTermination(t, event)
	publishTermination(t, event)
	require.Eventually(t, func() bool { return len(a.creditNotes("c1")) == 1 }, 30*time.Second, 100*time.Millisecond, "the event makes the credit note")
	time.Sleep(time.Second) // the redelivery has been handled by now
	notes := a.creditNotes("c1")
	require.Len(t, notes, 1, "a redelivery credits nothing again")
	n := notes[0]
	assert.Equal(t, "CreditNote", n["@type"])
	assert.Equal(t, "issued", n["state"])
	assert.Equal(t, money("EUR", 6.45), n["taxExcludedAmount"])
	assert.Equal(t, money("EUR", 7.74), n["taxIncludedAmount"])
	assert.Equal(t, []any{map[string]any{"taxRate": 0.2, "taxAmount": money("EUR", 1.29)}}, n["appliedTax"], "the VAT of the charge, reversed")
	assert.Equal(t, map[string]any{"id": charge["id"], "@referredType": "AppliedCustomerBillingRate"}, n["originalCharge"])
	assert.NotContains(t, n, "originalBill", "the charge is not on a bill yet")
	proRata := n["proRata"].(map[string]any)
	assert.Equal(t, 31.0, proRata["daysInPeriod"])
	assert.Equal(t, 20.0, proRata["unusedDays"])
	assert.Equal(t, map[string]any{"startDateTime": "2026-12-10T00:00:00Z", "endDateTime": "2027-01-10T00:00:00Z"}, n["creditedPeriod"])

	code, run := a.run("c1", "")
	require.Equal(t, http.StatusCreated, code, run)
	bill := run["customerBill"].([]any)[0].(map[string]any)
	lines := bill["appliedCustomerBillingRate"].([]any)
	require.Len(t, lines, 2)
	credit := lines[1].(map[string]any)
	assert.Equal(t, "credit", credit["type"])
	assert.Equal(t, n["id"], credit["id"])
	assert.Equal(t, money("EUR", -6.45), credit["taxExcludedAmount"])
	assert.Equal(t, money("EUR", -7.74), credit["taxIncludedAmount"])
	assert.Equal(t, money("EUR", 4.26), bill["taxIncludedAmount"], "12.00 less the credit of 7.74")
	assert.Equal(t, money("EUR", 12.00), bill["paidAtCheckoutAmount"])
	assert.Equal(t, money("EUR", -7.74), bill["amountDue"], "paid at checkout and not used: the bill owes the customer")
	assert.Equal(t, []any{map[string]any{"taxCategory": "VAT", "taxRate": 0.2, "taxAmount": money("EUR", 0.71),
		"taxableAmount": money("EUR", 3.55)}}, bill["taxItem"], "the VAT summary of the bill is net of the reversal")

	billID := bill["id"].(string)
	require.Eventually(t, func() bool { return len(billEvents(billID)) == 1 }, 30*time.Second, 20*time.Millisecond)
	assert.JSONEq(t, `{"billId":"`+billID+`","billingAccountId":"c1","customerId":"c1","period":"`+run["period"].(string)+`",
		"currency":"EUR","gross":"4.26","amountDue":"0.00","creditBalance":"7.74","billDate":"`+bill["billDate"].(string)+`"}`, billEvents(billID)[0].Body)

	applied := a.creditNotes("c1")[0]
	assert.Equal(t, "applied", applied["state"])
	assert.Equal(t, map[string]any{"id": billID, "href": bill["href"], "@referredType": "CustomerBill"}, applied["appliedBill"])
	assert.Equal(t, applied["appliedBill"], applied["originalBill"], "the charge went on the same bill")

	code, again := a.run("c1", "")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "alreadyBilled", again["state"])
	assert.Len(t, a.creditNotes("c1"), 1)
}

// TestRun_AnAccountWithOnlyACreditGetsAFinalBillWithANegativeBalance: the charge was billed
// elsewhere (Rating says isBilled), so the credit is all that is left to bill.
func TestRun_AnAccountWithOnlyACreditGetsAFinalBillWithANegativeBalance(t *testing.T) {
	charge, event := creditScenario("c2")
	charge["isBilled"] = true
	rs := httptest.NewServer(&fakeRating{charges: map[string][]map[string]any{"c2": {charge}}})
	defer rs.Close()
	a := startService(t, rs.URL)
	publishTermination(t, event)
	require.Eventually(t, func() bool { return len(a.creditNotes("c2")) == 1 }, 30*time.Second, 100*time.Millisecond)

	code, run := a.run("c2", "")

	require.Equal(t, http.StatusCreated, code, run)
	bill := run["customerBill"].([]any)[0].(map[string]any)
	assert.Len(t, bill["appliedCustomerBillingRate"], 1)
	assert.Equal(t, money("EUR", -7.74), bill["taxIncludedAmount"])
	assert.Equal(t, money("EUR", -7.74), bill["amountDue"])
	billID := bill["id"].(string)
	require.Eventually(t, func() bool { return len(billEvents(billID)) == 1 }, 30*time.Second, 20*time.Millisecond)
	var payload map[string]string
	require.NoError(t, json.Unmarshal([]byte(billEvents(billID)[0].Body), &payload))
	assert.Equal(t, "0.00", payload["gross"], "the consumers read non-negative amounts")
	assert.Equal(t, "0.00", payload["amountDue"])
	assert.Equal(t, "7.74", payload["creditBalance"])
}

// TestRun_ARatingOutageDoesNotLoseTheTerminationOrItsCredit: with Rating down the event is still
// handled (billing stops for the item) and the next bill run settles the credit.
func TestRun_ARatingOutageDoesNotLoseTheTerminationOrItsCredit(t *testing.T) {
	charge, event := creditScenario("c3")
	rating := &fakeRating{charges: map[string][]map[string]any{"c3": {charge}}, down: true}
	rs := httptest.NewServer(rating)
	defer rs.Close()
	dbURL := newDatabase(t, "inv_credit_down")
	a := startServiceOn(t, rs.URL, dbURL)
	publishTermination(t, event)
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()
	require.Eventually(t, func() bool {
		var n int64
		_ = db.Raw(`SELECT count(*) FROM terminated_items WHERE billing_account_id = 'c3'`).Scan(&n).Error
		return n == 1
	}, 30*time.Second, 100*time.Millisecond, "the termination is recorded although Rating is down")
	assert.Empty(t, a.creditNotes("c3"))

	rating.mu.Lock()
	rating.down = false
	rating.mu.Unlock()
	code, run := a.run("c3", "")

	require.Equal(t, http.StatusCreated, code, run)
	assert.Len(t, a.creditNotes("c3"), 1, "the bill run settled the credit")
	assert.Len(t, run["customerBill"].([]any)[0].(map[string]any)["appliedCustomerBillingRate"], 2)
}

func TestRun_CreditNotesAreReadByAccountAndId(t *testing.T) {
	a := startService(t, httptest.NewServer(&fakeRating{}).URL)

	code, _, _ := a.do(http.MethodGet, "/tmf-api/customerBillManagement/v4/creditNote", "")
	assert.Equal(t, http.StatusBadRequest, code, "an account is required")
	code, _, _ = a.do(http.MethodGet, "/tmf-api/customerBillManagement/v4/creditNote/"+uuid.NewString(), "")
	assert.Equal(t, http.StatusNotFound, code)
	assert.Empty(t, a.creditNotes("nobody"))
}

// setClock moves the service's clock for the test; the returned function sets the time it reads.
func setClock(t *testing.T, at time.Time) func(time.Time) {
	t.Helper()
	var now atomic.Pointer[time.Time]
	now.Store(&at)
	orig := clock
	clock = func() time.Time { return *now.Load() }
	t.Cleanup(func() { clock = orig })
	return func(v time.Time) { now.Store(&v) }
}

// TestRun_TheAccountCreditIsCarriedToALaterBillExactlyOnceUnderConcurrentRuns drives the carry end
// to end with the real broker, database and HTTP API, moving the service's clock across periods
// (a real bill run refuses a period that has not begun): the credit of an ended product makes a
// credit-only bill in March (creditBalance 7.74 on evt.bill.issued), and then runs of April and May
// race, eight at a time: whichever bill wins takes the balance over, once, and the other bills
// take nothing.
func TestRun_TheAccountCreditIsCarriedToALaterBillExactlyOnceUnderConcurrentRuns(t *testing.T) {
	setNow := setClock(t, time.Date(2027, 3, 15, 10, 0, 0, 0, time.UTC))
	credited, event := creditScenario("c4")
	credited["isBilled"] = true
	april := ratedCharge("oneTime", time.Date(2027, 4, 10, 8, 0, 0, 0, time.UTC), 10.00, 2.00, 0.2, "po-2", "i1")
	may := ratedCharge("oneTime", time.Date(2027, 5, 10, 8, 0, 0, 0, time.UTC), 10.00, 2.00, 0.2, "po-3", "i1")
	rs := httptest.NewServer(&fakeRating{charges: map[string][]map[string]any{"c4": {credited, april, may}}})
	defer rs.Close()
	a := startService(t, rs.URL)
	publishTermination(t, event)
	require.Eventually(t, func() bool { return len(a.creditNotes("c4")) == 1 }, 30*time.Second, 100*time.Millisecond)

	code, run := a.run("c4", "2027-03")
	require.Equal(t, http.StatusCreated, code, run)
	first := run["customerBill"].([]any)[0].(map[string]any)
	firstID := first["id"].(string)
	assert.Equal(t, money("EUR", 7.74), first["creditBalance"])
	require.Eventually(t, func() bool { return len(billEvents(firstID)) == 1 }, 30*time.Second, 20*time.Millisecond)
	assert.Contains(t, billEvents(firstID)[0].Body, `"creditBalance":"7.74"`)

	setNow(time.Date(2027, 5, 20, 10, 0, 0, 0, time.UTC))
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		period := []string{"2027-04", "2027-05"}[i%2]
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, out := a.run("c4", period)
			assert.Contains(t, []int{http.StatusOK, http.StatusCreated}, code, out)
		}()
	}
	wg.Wait()

	_, _, raw := a.do(http.MethodGet, "/tmf-api/customerBillManagement/v4/customerBill?billingAccount.id=c4", "")
	var bills []map[string]any
	require.NoError(t, json.Unmarshal(raw, &bills))
	var carrying []map[string]any
	var carried float64
	for _, b := range bills {
		if from := b["carriedFrom"].([]any); len(from) > 0 {
			require.Equal(t, []any{map[string]any{"id": firstID, "href": from[0].(map[string]any)["href"], "@referredType": "CustomerBill"}}, from)
			carrying = append(carrying, b)
		}
		carried += b["carriedCreditAmount"].(map[string]any)["value"].(float64)
	}
	require.Len(t, carrying, 1, "one bill takes the balance over")
	assert.InDelta(t, 7.74, carried, 0.001, "the balance is taken once, not once per racing run")
	taker := carrying[0]
	assert.Equal(t, money("EUR", 7.74), taker["carriedCreditAmount"])
	gross := taker["taxIncludedAmount"].(map[string]any)["value"].(float64)
	assert.InDelta(t, gross-7.74, taker["amountDue"].(map[string]any)["value"].(float64), 0.001, "the balance is taken off what is due")
	assert.Equal(t, money("EUR", 0), taker["creditBalance"])

	_, _, raw = a.do(http.MethodGet, "/tmf-api/customerBillManagement/v4/customerBill/"+firstID, "")
	var after map[string]any
	require.NoError(t, json.Unmarshal(raw, &after))
	assert.Equal(t, taker["id"], after["carriedTo"].(map[string]any)["id"], "the credit-only bill points at the bill that took it")

	takerID := taker["id"].(string)
	require.Eventually(t, func() bool { return len(billEvents(takerID)) == 1 }, 30*time.Second, 20*time.Millisecond)
	var payload map[string]string
	require.NoError(t, json.Unmarshal([]byte(billEvents(takerID)[0].Body), &payload))
	assert.Equal(t, "0.00", payload["creditBalance"])
	assert.Equal(t, fmt.Sprintf("%.2f", gross-7.74), payload["amountDue"])
}

// publishOrderCompleted sends evt.order.management.completed for the order through the broker, the
// way Order Management does, and waits until the service has recorded its saga.
func publishOrderCompleted(t *testing.T, dbURL string, orders map[string]string) {
	t.Helper()
	conn, err := amqp.Dial(brokerURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclare("ex.domain.order", "topic", true, false, false, false, nil))
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()
	for order, saga := range orders {
		body := fmt.Sprintf(`{"sagaId":%q,"orderId":%q,"customerId":"c1","cartId":"","items":[{"id":"i1","offeringId":"off-1","quantity":2}]}`, saga, order)
		require.NoError(t, ch.PublishWithContext(context.Background(), "ex.domain.order", rabbitmq.EvtOrderManagementCompleted, false, false,
			amqp.Publishing{ContentType: "application/json", Body: []byte(body)}))
	}
	require.Eventually(t, func() bool {
		var n int64
		_ = db.Raw(`SELECT count(*) FROM order_sagas`).Scan(&n).Error
		return n == int64(len(orders))
	}, 30*time.Second, 100*time.Millisecond, "the saga of every completed order must be recorded")
}

func amountOf(t *testing.T, m map[string]any, field string) float64 {
	t.Helper()
	return m[field].(map[string]any)["value"].(float64)
}

// TestRun_TheBillLinksItsPaymentsAndLaterPaymentsSettleIt drives the whole link over the real wiring
// (broker, database, HTTP) against stand-ins of Rating and Account Payment: the order completed event
// names the saga that paid for each order, the bill run prepaid the recurring lines of an order by
// its checkout payment (a cent short: rounding, recorded), held back the charges of an order it has
// not heard of and of one whose payment is not on the account, and later payments naming the bill
// reduce its amount due and move its state, once each, while payments that name nothing, another
// customer's bill or no bill at all change nothing.
func TestRun_TheBillLinksItsPaymentsAndLaterPaymentsSettleIt(t *testing.T) {
	now := time.Now().UTC()
	rating := &fakeRating{charges: map[string][]map[string]any{"c1": {
		ratedCharge("recurring", now.Add(-time.Minute), 99.98, 20.00, 0.2, "o1", "i1"), // 119.98, paid 119.97
		ratedCharge("oneTime", now.Add(-time.Minute), 10.00, 2.00, 0.2, "o1", "i1"),    // 12.00, not paid at checkout
		ratedCharge("recurring", now.Add(-time.Minute), 5.00, 1.00, 0.2, "o2", "i1"),   // order not heard of
		ratedCharge("recurring", now.Add(-time.Minute), 5.00, 1.00, 0.2, "o3", "i1"),   // payment not on the account
	}}}
	rs := httptest.NewServer(rating)
	defer rs.Close()
	ap := &fakeAccountPayment{}
	checkout := payment("saga-1", "done", 119.97, "")
	ap.add("c1", checkout)
	aps := httptest.NewServer(ap)
	defer aps.Close()
	dbURL := newDatabase(t, "inv_alloc")
	a := startServiceWith(t, dbURL, map[string]string{"RATING_URL": rs.URL, "ACCOUNT_PAYMENT_URL": aps.URL})
	publishOrderCompleted(t, dbURL, map[string]string{"o1": "saga-1", "o3": "saga-3"})

	code, out := a.run("c1", "")
	require.Equal(t, http.StatusCreated, code, out)
	reasons := map[string]string{}
	for _, h := range out["heldCharge"].([]any) {
		reasons[h.(map[string]any)["id"].(string)] = h.(map[string]any)["reason"].(string)
	}
	assert.ElementsMatch(t, []string{"orderNotRecorded", "checkoutPaymentNotFound"}, []string{reasons[idOf(rating, "o2")], reasons[idOf(rating, "o3")]})
	bill := out["customerBill"].([]any)[0].(map[string]any)
	billID := bill["id"].(string)
	assert.Len(t, bill["appliedCustomerBillingRate"], 2, "the held charges are not on the bill")
	assert.Equal(t, 119.98, amountOf(t, bill, "paidAtCheckoutAmount"), "the line counts as paid in full: the payment was a cent short")
	assert.Equal(t, 12.00, amountOf(t, bill, "amountDue"), "the one-time fee is owed")
	assert.Equal(t, "partiallyPaid", bill["state"])
	links := bill["payment"].([]any)
	require.Len(t, links, 1)
	link := links[0].(map[string]any)
	assert.Equal(t, checkout["id"], link["id"], "the bill names the payment that paid it")
	assert.Equal(t, "checkout", link["kind"])
	assert.Equal(t, "o1", link["orderId"])
	assert.Equal(t, 119.98, amountOf(t, link, "allocatedAmount"), "what the bill took: the allocations add up to paidAtCheckoutAmount")
	assert.Equal(t, 0.01, amountOf(t, link, "roundingAmount"), "the cent the bill wrote off is recorded")
	written := out["writtenOff"].([]any)
	require.Len(t, written, 1, "and reported in the bill run")
	assert.Equal(t, 0.01, amountOf(t, written[0].(map[string]any), "amount"))
	assert.Equal(t, "o1", written[0].(map[string]any)["orderId"])

	allocate := func() map[string]any {
		t.Helper()
		code, _, raw := a.do(http.MethodPost, "/tmf-api/customerBillManagement/v4/paymentAllocation", `{"billingAccount":{"id":"c1"}}`)
		require.Equal(t, http.StatusOK, code, string(raw))
		var res map[string]any
		require.NoError(t, json.Unmarshal(raw, &res))
		return res
	}
	readBill := func() map[string]any {
		t.Helper()
		code, _, raw := a.do(http.MethodGet, "/tmf-api/customerBillManagement/v4/customerBill/"+billID, "")
		require.Equal(t, http.StatusOK, code, string(raw))
		var b map[string]any
		require.NoError(t, json.Unmarshal(raw, &b))
		return b
	}

	// What names no bill, a bill that is not the customer's, or is declined, changes nothing.
	ap.add("c1", payment("key-none", "done", 4.00, ""))
	ap.add("c1", payment("key-foreign", "done", 3.00, uuid.NewString()))
	ap.add("c1", payment("key-declined", "declined", 2.00, billID))
	res := allocate()
	assert.Empty(t, res["allocated"], "an unallocated payment leaves the amount due as it was")
	assert.Len(t, res["skipped"], 1)
	assert.Equal(t, 12.00, amountOf(t, readBill(), "amountDue"))

	// A later payment naming the bill is allocated, once however often it is read.
	first := payment("key-a", "done", 5.00, billID)
	ap.add("c1", first)
	res = allocate()
	require.Len(t, res["allocated"], 1)
	assert.Equal(t, first["id"], res["allocated"].([]any)[0].(map[string]any)["payment"].(map[string]any)["id"])
	b := readBill()
	assert.Equal(t, 7.00, amountOf(t, b, "amountDue"))
	assert.Equal(t, 5.00, amountOf(t, b, "paidAmount"))
	assert.Equal(t, "partiallyPaid", b["state"])
	assert.Empty(t, allocate()["allocated"], "the same payment is not allocated twice")
	assert.Equal(t, 7.00, amountOf(t, readBill(), "amountDue"))

	// The rest settles it, and a bill run (the period is billed already) allocates before it answers.
	ap.add("c1", payment("key-b", "done", 7.00, billID))
	code, run2 := a.run("c1", "")
	require.Equal(t, http.StatusOK, code, run2)
	assert.Equal(t, "alreadyBilled", run2["state"])
	b = readBill()
	assert.Zero(t, amountOf(t, b, "amountDue"))
	assert.Equal(t, "settled", b["state"])
	assert.Len(t, b["payment"], 3)

	// Payments being unreadable is an answer of its own, and nothing changes.
	ap.mu.Lock()
	ap.down = true
	ap.mu.Unlock()
	code, _, raw := a.do(http.MethodPost, "/tmf-api/customerBillManagement/v4/paymentAllocation", `{"billingAccount":{"id":"c1"}}`)
	assert.Equal(t, http.StatusBadGateway, code)
	assert.Contains(t, string(raw), "paymentsUnavailable")
	code, _ = a.run("c1", "")
	assert.Equal(t, http.StatusBadGateway, code, "a bill run that cannot tell what was paid bills nothing")
}

// idOf is the id of the charge of the order in the Rating stand-in's account c1.
func idOf(r *fakeRating, order string) string {
	for _, c := range r.charges["c1"] {
		for _, ch := range c["characteristic"].([]map[string]string) {
			if ch["name"] == "orderId" && ch["value"] == order {
				return c["id"].(string)
			}
		}
	}
	return ""
}

// publishPaymentRefunded sends evt.payment.refunded through the broker the way Account Payment does
// after an operator refunded a bill payment.
func publishPaymentRefunded(t *testing.T, customer, paymentID, billID string) {
	t.Helper()
	conn, err := amqp.Dial(brokerURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclare("ex.domain.order", "topic", true, false, false, false, nil))
	body := fmt.Sprintf(`{"paymentId":%q,"billingAccountId":%q,"customerId":%q,"billId":%q,"result":"refunded","amount":{"value":"5.00","currency":"EUR"},"reference":"rf-1"}`,
		paymentID, uuid.NewString(), customer, billID)
	require.NoError(t, ch.PublishWithContext(context.Background(), "ex.domain.order", rabbitmq.EvtPaymentRefunded, false, false,
		amqp.Publishing{ContentType: "application/json", Body: []byte(body)}))
}

// A refunded bill payment is taken off its bill when the notice arrives, without any bill run or
// paymentAllocation call: the amount due goes back up and the state follows. The notice redelivered,
// and delivered while bill runs race for the same account, reverses it once.
func TestRun_ARefundNoticeTakesThePaymentOffItsBillWithoutABillRun(t *testing.T) {
	now := time.Now().UTC()
	rating := &fakeRating{charges: map[string][]map[string]any{"c1": {
		ratedCharge("oneTime", now.Add(-time.Minute), 10.00, 2.00, 0.2, "o1", "i1"), // 12.00
	}}}
	rs := httptest.NewServer(rating)
	defer rs.Close()
	ap := &fakeAccountPayment{}
	aps := httptest.NewServer(ap)
	defer aps.Close()
	dbURL := newDatabase(t, "inv_refund")
	a := startServiceWith(t, dbURL, map[string]string{"RATING_URL": rs.URL, "ACCOUNT_PAYMENT_URL": aps.URL})
	publishOrderCompleted(t, dbURL, map[string]string{"o1": "saga-1"})
	ap.add("c1", payment("saga-1", "done", 0.01, ""))

	code, out := a.run("c1", "")
	require.Equal(t, http.StatusCreated, code, out)
	billID := out["customerBill"].([]any)[0].(map[string]any)["id"].(string)
	paid := payment("key-a", "done", 5.00, billID)
	ap.add("c1", paid)
	readBill := func() map[string]any {
		t.Helper()
		code, _, raw := a.do(http.MethodGet, "/tmf-api/customerBillManagement/v4/customerBill/"+billID, "")
		require.Equal(t, http.StatusOK, code, string(raw))
		var b map[string]any
		require.NoError(t, json.Unmarshal(raw, &b))
		return b
	}
	code, _, raw := a.do(http.MethodPost, "/tmf-api/customerBillManagement/v4/paymentAllocation", `{"billingAccount":{"id":"c1"}}`)
	require.Equal(t, http.StatusOK, code, string(raw))
	require.Equal(t, 7.00, amountOf(t, readBill(), "amountDue"), "the payment is allocated")

	// Account Payment refunds it and says so. Nobody calls Billing's API.
	ap.mu.Lock()
	paid["status"] = "refunded"
	ap.mu.Unlock()
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(2)
		go func() { defer wg.Done(); publishPaymentRefunded(t, "c1", paid["id"].(string), billID) }()
		go func() { defer wg.Done(); a.run("c1", "") }()
	}
	wg.Wait()

	require.Eventually(t, func() bool { return amountOf(t, readBill(), "amountDue") == 12.00 }, 30*time.Second, 100*time.Millisecond,
		"the refunded payment came off the bill without a bill run being asked for it")
	time.Sleep(500 * time.Millisecond) // let the redelivered notices and the racing runs finish
	b := readBill()
	assert.Equal(t, 12.00, amountOf(t, b, "amountDue"), "taken off once, however many notices and runs")
	assert.Zero(t, amountOf(t, b, "paidAmount"))
}

// fakeOrderManagement stands in for Order Management's productOrder read: a valid bearer token with
// the order:read:any scope, or nothing. orders maps an order id to its answer.
type fakeOrderManagement struct {
	orders  map[string]string
	refused atomic.Int64
	asked   atomic.Int64
}

func (f *fakeOrderManagement) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	authn, _ := apiauth.New(testIssuer.Config())
	p, err := authn.Authenticate(r.Context(), strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if err != nil || !p.HasScope("order:read:any") {
		f.refused.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	f.asked.Add(1)
	body, ok := f.orders[strings.TrimPrefix(r.URL.Path, "/tmf-api/productOrderingManagement/v4/productOrder/")]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	_, _ = fmt.Fprint(w, body)
}

// An order completed before Billing recorded the link is backfilled from Order Management by the bill
// run, and only when it is a completed order of the account.
func TestRun_BackfillsTheSagaOfAnOrderCompletedBeforeItWasRecorded(t *testing.T) {
	now := time.Now().UTC()
	rating := &fakeRating{charges: map[string][]map[string]any{"c1": {
		ratedCharge("recurring", now.Add(-time.Minute), 10.00, 2.00, 0.2, "old", "i1"),     // completed before, c1's
		ratedCharge("recurring", now.Add(-time.Minute), 10.00, 2.00, 0.2, "foreign", "i1"), // another customer's order
		ratedCharge("recurring", now.Add(-time.Minute), 10.00, 2.00, 0.2, "pending", "i1"), // not completed
	}}}
	rs := httptest.NewServer(rating)
	defer rs.Close()
	om := &fakeOrderManagement{orders: map[string]string{
		"old":     `{"id":"old","externalId":"saga-old","state":"completed","relatedParty":[{"id":"c1","role":"customer"}]}`,
		"foreign": `{"id":"foreign","externalId":"saga-f","state":"completed","relatedParty":[{"id":"c2","role":"customer"}]}`,
		"pending": `{"id":"pending","externalId":"saga-p","state":"acknowledged","relatedParty":[{"id":"c1","role":"customer"}]}`,
	}}
	oms := httptest.NewServer(om)
	defer oms.Close()
	ap := &fakeAccountPayment{}
	ap.add("c1", payment("saga-old", "done", 12.00, ""))
	aps := httptest.NewServer(ap)
	defer aps.Close()
	dbURL := newDatabase(t, "inv_backfill")
	a := startServiceWith(t, dbURL, map[string]string{
		"RATING_URL": rs.URL, "ACCOUNT_PAYMENT_URL": aps.URL,
		"ORDER_MANAGEMENT_URL": oms.URL, "ORDER_MANAGEMENT_CLIENT_ID": "billing-invoicing-orders", "ORDER_MANAGEMENT_CLIENT_SECRET": "s3cret3",
	})

	code, out := a.run("c1", "")

	require.Equal(t, http.StatusCreated, code, out)
	bill := out["customerBill"].([]any)[0].(map[string]any)
	assert.Len(t, bill["appliedCustomerBillingRate"], 1, "only the backfilled order is billed")
	assert.Equal(t, 12.00, amountOf(t, bill, "paidAtCheckoutAmount"), "the order's checkout payment prepays it")
	assert.Len(t, out["heldCharge"], 2, "the other customer's order and the uncompleted one stay held")
	assert.Zero(t, om.refused.Load(), "Billing presents its own order:read:any token")
	assert.EqualValues(t, 3, om.asked.Load())
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()
	var sagas []string
	require.NoError(t, db.Raw(`SELECT order_id || '=' || saga_id FROM order_sagas ORDER BY order_id`).Scan(&sagas).Error)
	assert.Equal(t, []string{"old=saga-old"}, sagas)
}

func TestRun_OrderManagementConfiguration(t *testing.T) {
	err := run(context.Background(), envWith(map[string]string{"ORDER_MANAGEMENT_URL": "order-management:8080"}))
	assert.EqualError(t, err, "ORDER_MANAGEMENT_URL must be an http(s) URL")
	err = run(context.Background(), envWith(map[string]string{"ORDER_MANAGEMENT_URL": "http://om.invalid"}))
	assert.EqualError(t, err, "ORDER_MANAGEMENT_CLIENT_ID environment variable is required with ORDER_MANAGEMENT_URL: Order Management only answers a bearer token")
	src, err := orderSource(func(string) string { return "" })
	assert.NoError(t, err)
	assert.Nil(t, src, "without the URL there is no backfill")
}

func TestRenewing_AFreshCredentialWithTheSettingsOfTheOneItWrapsAfterInvalidate(t *testing.T) {
	var issued int
	var forms []url.Values
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		forms = append(forms, r.PostForm)
		issued++
		_, _ = fmt.Fprintf(w, `{"access_token":"tok-%d","expires_in":3600}`, issued)
	}))
	defer issuer.Close()
	r := renewing(&apiauth.ClientCredentials{TokenURL: issuer.URL, Audience: "aud", Scope: "order:read:any", ClientID: "id", ClientSecret: "sec"})

	a, h, err := r.TokenFor(context.Background())
	require.NoError(t, err)
	again, err := r.Token(context.Background())
	require.NoError(t, err)
	r.Invalidate(h)
	b, err := r.Token(context.Background())
	require.NoError(t, err)

	assert.Equal(t, "tok-1", a)
	assert.Equal(t, "tok-1", again, "cached until invalidated")
	assert.Equal(t, "tok-2", b)
	require.Len(t, forms, 2)
	assert.Equal(t, forms[0], forms[1], "the new credential asks for the same client, audience and scope")
	assert.Equal(t, "sec", forms[1].Get("client_secret"))
}

// TestStartServiceWith_IsolatesByDefault pins that starting the service puts it on a virtual host
// of its own, and that starting it again in the same test keeps that host.
func TestStartServiceWith_IsolatesByDefault(t *testing.T) {
	before := brokerURL
	dbURL := newDatabase(t, "inv_isolate")
	startServiceWith(t, dbURL, map[string]string{})
	first := brokerURL
	require.True(t, strings.HasPrefix(first, strings.TrimRight(before, "/")+"/t"), "got %q, want a per-test vhost under %q", first, before)
	startServiceWith(t, dbURL, map[string]string{})
	assert.Equal(t, first, brokerURL, "a second start in one test must keep its vhost")
}

// recordingT is a testing.TB whose Fatalf records instead of ending the test.
type recordingT struct {
	testing.TB
	fatal   string
	cleanup []func()
}

func (r *recordingT) Helper() {}
func (r *recordingT) Fatalf(format string, args ...any) {
	r.fatal = fmt.Sprintf(format, args...)
}
func (r *recordingT) Cleanup(f func()) { r.cleanup = append(r.cleanup, f) }

// TestGuardSequential_FailsWhenAnotherTestIsolating pins that a second isolation while one is
// active fails, and that the guard is released on cleanup.
func TestGuardSequential_FailsWhenAnotherTestIsolating(t *testing.T) {
	var active atomic.Bool
	first, second := &recordingT{}, &recordingT{}
	guardSequential(first, &active)
	require.Empty(t, first.fatal)
	guardSequential(second, &active)
	assert.Contains(t, second.fatal, "must not run in parallel")
	assert.Empty(t, second.cleanup, "a refused guard must not release the holder's flag")
	for _, f := range first.cleanup {
		f()
	}
	third := &recordingT{}
	guardSequential(third, &active)
	assert.Empty(t, third.fatal, "the guard is free again after the holder's cleanup")
}

// TestStartContainer_RetriesOnce pins the single retry: a failed first start is terminated and
// retried, a second failure is returned, and a first success is not retried.
func TestStartContainer_RetriesOnce(t *testing.T) {
	ctx := context.Background()
	deadline := time.Now().Add(time.Hour)
	calls := 0
	c, err := startContainer[postgres.PostgresContainer](ctx, deadline, func(context.Context, time.Duration) (*postgres.PostgresContainer, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("timeout")
		}
		return nil, nil
	})
	require.NoError(t, err)
	assert.Nil(t, c)
	assert.Equal(t, 2, calls)

	calls = 0
	_, err = startContainer[postgres.PostgresContainer](ctx, deadline, func(context.Context, time.Duration) (*postgres.PostgresContainer, error) {
		calls++
		return nil, errors.New("down")
	})
	require.EqualError(t, err, "down")
	assert.Equal(t, 2, calls)

	calls = 0
	_, err = startContainer[postgres.PostgresContainer](ctx, deadline, func(context.Context, time.Duration) (*postgres.PostgresContainer, error) {
		calls++
		return nil, nil
	})
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
}

// TestStartContainer_BoundsAttemptsByBudget pins that each attempt gets the per-attempt timeout
// when the budget allows, only what is left when it is shorter, and that an exhausted budget
// fails with the budget error instead of starting anything.
func TestStartContainer_BoundsAttemptsByBudget(t *testing.T) {
	ctx := context.Background()
	var got []time.Duration
	_, err := startContainer[postgres.PostgresContainer](ctx, time.Now().Add(time.Hour), func(_ context.Context, d time.Duration) (*postgres.PostgresContainer, error) {
		got = append(got, d)
		return nil, errors.New("slow")
	})
	require.Error(t, err)
	assert.Equal(t, []time.Duration{containerAttemptTimeout, containerAttemptTimeout}, got)

	got = nil
	_, err = startContainer[postgres.PostgresContainer](ctx, time.Now().Add(30*time.Second), func(_ context.Context, d time.Duration) (*postgres.PostgresContainer, error) {
		got = append(got, d)
		return nil, errors.New("slow")
	})
	require.Error(t, err)
	require.NotEmpty(t, got)
	for _, d := range got {
		assert.Greater(t, d, time.Duration(0))
		assert.LessOrEqual(t, d, 30*time.Second)
	}

	started := false
	_, err = startContainer[postgres.PostgresContainer](ctx, time.Now().Add(-time.Second), func(context.Context, time.Duration) (*postgres.PostgresContainer, error) {
		started = true
		return nil, nil
	})
	require.EqualError(t, err, "container start budget exhausted")
	assert.False(t, started)
}
