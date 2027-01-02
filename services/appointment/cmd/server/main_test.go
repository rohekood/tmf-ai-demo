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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	rabbitmqContainer "github.com/testcontainers/testcontainers-go/modules/rabbitmq"
	"github.com/testcontainers/testcontainers-go/wait"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/apiauth/apiauthtest"
	"tmf/pkg/outbox"
	"tmf/pkg/porttest"
	"tmf/pkg/rabbitmq"
	"tmf/services/appointment/internal/adapter/httpserver"
)

// testIssuer is the token issuer the service under test trusts, started by TestMain.
var testIssuer *apiauthtest.Issuer

// allScopes is every scope the API checks: the operator's token.
var allScopes = []string{
	"appointment:read:any", "appointment:create:any", "appointment:update:any",
	"workorder:read:any", "workorder:update:any", "technician:manage:any",
}

// token mints a token of the test issuer.
func token(sub, customer string, scopes ...string) string {
	return testIssuer.Token(apiauthtest.Claims{Sub: sub, Customer: customer, Scopes: scopes})
}

// operatorToken is the token the helpers send unless a test says otherwise.
func operatorToken() string { return token("test-operator", "", allScopes...) }

// adminURL is the test Postgres (database admin_db), set by TestMain.
var adminURL string

// brokerURL is the RABBITMQ_URL the tests pass: the test RabbitMQ (set by TestMain) that the
// consumer of cancelled product orders connects to. newPublisher is replaced by a recording fake,
// so the relay never reaches it.
var brokerURL string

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

	rmq, err := rabbitmqContainer.Run(ctx, "rabbitmq:3.12-management-alpine")
	defer func() {
		if rmq != nil {
			_ = rmq.Terminate(ctx)
		}
	}()
	if err != nil {
		log.Printf("failed to start rabbitmq: %v", err)
		return 1
	}
	if brokerURL, err = rmq.AmqpURL(ctx); err != nil {
		log.Printf("failed to get the rabbitmq AMQP URL: %v", err)
		return 1
	}
	if err = awaitBroker(brokerURL, brokerReadyTimeout); err != nil {
		log.Printf("rabbitmq container started but the broker is not ready: %v", err)
		return 1
	}

	// HTTP_PORT=0 is never valid configuration, so tests ask for a kernel-assigned port with the
	// sentinel value, which the listen seam turns into port 0.
	defaultPort = porttest.Sentinel
	var stopIssuer func()
	testIssuer, stopIssuer = apiauthtest.Start()
	defer stopIssuer()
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

// envOf is the environment of a run: vars, with the test issuer and audience unless vars sets
// them (an empty value included, to start a run without auth configuration).
// testRefKey is the ERASURE_REF_KEY of the tests that start the service (64 hex characters).
const testRefKey = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"

func envOf(vars map[string]string) func(string) string {
	return func(k string) string {
		if v, ok := vars[k]; ok {
			return v
		}
		switch k {
		case "AUTH_ISSUER_URL":
			return testIssuer.URL
		case "AUTH_AUDIENCE":
			return apiauthtest.Audience
		case "APP_ENV":
			// A dev environment: the erasure key falls back to the public development key.
			return "test"
		case "ERASURE_REF_KEY":
			return testRefKey
		}
		return ""
	}
}

// startRun runs the service in the background on a fresh database and returns the address it
// bound, a cancel func and the channel run's result arrives on.
func startRun(t *testing.T) (addr string, stopRun func(), done chan error, fake *fakePublisher) {
	t.Helper()
	return startRunWith(t, map[string]string{"APPOINTMENT_STANDIN_SEED_CREW": "true"})
}

// shift is how far the clock of the use case is ahead of the real one, in nanoseconds.
var shift atomic.Int64

// jumpTo moves the clock of the use case to at, for the rest of the test: a work order can only
// start once its slot has, and the slots lie days ahead.
func jumpTo(t *testing.T, at time.Time) {
	t.Helper()
	orig := clock
	clock = func() time.Time { return time.Now().Add(time.Duration(shift.Load())) }
	shift.Store(int64(time.Until(at)))
	t.Cleanup(func() { clock = orig; shift.Store(0) })
}

// startRunWith is startRun with more environment than the database and the broker (a DB_URL of
// its own too, to run on a database a run before it left).
func startRunWith(t *testing.T, extra map[string]string) (addr string, stopRun func(), done chan error, fake *fakePublisher) {
	t.Helper()
	return startRunProviders(t, extra, defaultProviders())
}

// startRunProviders is startRunWith over an explicit table of workforce providers.
func startRunProviders(t *testing.T, extra map[string]string, providers providerTable) (addr string, stopRun func(), done chan error, fake *fakePublisher) {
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
	env := map[string]string{"DB_URL": extra["DB_URL"], "RABBITMQ_URL": brokerURL}
	if env["DB_URL"] == "" {
		env["DB_URL"] = newDatabase(t)
	}
	for k, v := range extra {
		env[k] = v
	}
	go func() { done <- runWith(ctx, envOf(env), providers) }()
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
	// The operator's token unless the test sends its own Authorization (empty: none).
	if _, own := headers["Authorization"]; !own {
		req.Header.Set("Authorization", "Bearer "+operatorToken())
	}
	for k, v := range headers {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(out)
}

const (
	search = "/tmf-api/appointment/v4/searchTimeSlot"
	appts  = "/tmf-api/appointment/v4/appointment"
	orders = "/tmf-api/workOrderManagement/v4/workOrder"
)

// nextTuesday10 is a slot start the default calendar offers: 10:00 UTC of the first Tuesday that
// is at least two days away.
func nextTuesday10() time.Time {
	d := time.Now().UTC().AddDate(0, 0, 2)
	for d.Weekday() != time.Tuesday {
		d = d.AddDate(0, 0, 1)
	}
	return time.Date(d.Year(), d.Month(), d.Day(), 10, 0, 0, 0, time.UTC)
}

func slotBody(start time.Time, extra string) string {
	return fmt.Sprintf(`{"validFor":{"startDateTime":%q,"endDateTime":%q}%s}`,
		start.Format(time.RFC3339), start.Add(2*time.Hour).Format(time.RFC3339), extra)
}

func TestRun_ServesTheAPIAndTheProbesOverTheMigratedDatabase(t *testing.T) {
	addr, stop, done, fake := startRun(t)
	base := "http://" + addr

	code, _ := call(t, http.MethodGet, base+"/healthz", "")
	assert.Equal(t, http.StatusOK, code)
	code, _ = call(t, http.MethodGet, base+"/readyz", "")
	assert.Equal(t, http.StatusOK, code)

	start := nextTuesday10()
	code, body := call(t, http.MethodPost, base+search, fmt.Sprintf(
		`{"requestedTimeSlot":[{"validFor":{"startDateTime":%q,"endDateTime":%q}}]}`,
		start.Format(time.RFC3339), start.Add(24*time.Hour).Format(time.RFC3339)))
	require.Equal(t, http.StatusCreated, code, body)
	assert.Contains(t, body, start.Format(time.RFC3339), "the 10:00 slot is offered")

	code, body = call(t, http.MethodPost, base+appts, slotBody(start, `,"relatedParty":[{"id":"TECH-001","role":"technician"}]`))
	require.Equal(t, http.StatusCreated, code, body)
	code, body = call(t, http.MethodPost, base+appts, slotBody(start, `,"relatedParty":[{"id":"TECH-001","role":"technician"}]`))
	assert.Equal(t, http.StatusConflict, code, "the same technician and slot is refused: "+body)

	stop()
	select {
	case err := <-done:
		assert.NoError(t, err, "a cancelled context is a clean shutdown")
	case <-time.After(30 * time.Second):
		t.Fatal("run did not return after its context was cancelled")
	}
	assert.True(t, fake.closed.Load(), "the publisher is closed on shutdown")
}

// Booking and completing over REST reach the broker: the relay publishes the outbox rows to
// ex.domain.workforce with the caller's user (the token's subject) and correlation id.
func TestRun_PublishesTheEventsOfRESTWrites(t *testing.T) {
	addr, stop, done, fake := startRun(t)
	defer func() {
		stop()
		assert.NoError(t, <-done)
	}()
	base := "http://" + addr
	hdr := map[string]string{"X-User-ID": "alice", "X-Correlation-ID": "corr-42"}

	slotStart := nextTuesday10()
	code, body := callAs(t, http.MethodPost, base+appts, slotBody(slotStart, `,"relatedEntity":[{"id":"ord-1","role":"productOrder"}]`), hdr)
	require.Equal(t, http.StatusCreated, code, body)
	var created struct {
		ID            string
		RelatedEntity []struct{ ID, Role string }
	}
	require.NoError(t, json.Unmarshal([]byte(body), &created))
	var workOrderID string
	for _, e := range created.RelatedEntity {
		if e.Role == "workOrder" {
			workOrderID = e.ID
		}
	}
	require.NotEmpty(t, workOrderID)

	patchHdr := map[string]string{"Content-Type": "application/merge-patch+json"}
	code, body = callAs(t, http.MethodPatch, base+orders+"/"+workOrderID, `{"state":"completed"}`, patchHdr)
	require.Equal(t, http.StatusConflict, code, "an unstarted work order cannot complete: %s", body)
	code, body = callAs(t, http.MethodPatch, base+orders+"/"+workOrderID, `{"state":"inProgress"}`, patchHdr)
	require.Equal(t, http.StatusConflict, code, "a visit cannot start before its slot: %s", body)
	assert.Contains(t, body, "before its slot starts")
	jumpTo(t, slotStart)
	code, body = callAs(t, http.MethodPatch, base+orders+"/"+workOrderID, `{"state":"inProgress"}`, patchHdr)
	require.Equal(t, http.StatusOK, code, body)

	code, body = callAs(t, http.MethodPatch, base+orders+"/"+workOrderID, `{"state":"completed"}`,
		map[string]string{"X-User-ID": "alice", "X-Correlation-ID": "corr-42", "Content-Type": "application/merge-patch+json"})
	require.Equal(t, http.StatusOK, code, body)

	require.Eventually(t, func() bool { return len(fake.snapshot()) == 3 }, 30*time.Second, 50*time.Millisecond)
	got := fake.snapshot()
	for i, key := range []string{"evt.appointment.booked", "evt.workorder.created", "evt.workorder.completed"} {
		assert.Equal(t, "ex.domain.workforce", got[i].Exchange)
		assert.Equal(t, key, got[i].Key)
		assert.Equal(t, "test-operator", got[i].User, "the audit user is the token's subject, not the X-User-ID header")
		assert.Equal(t, "corr-42", got[i].Correlation)
	}
	assert.Contains(t, got[2].Body, workOrderID)

	code, body = call(t, http.MethodGet, base+appts+"/"+created.ID, "")
	require.Equal(t, http.StatusOK, code, body)
	assert.Contains(t, body, `"status":"completed"`)
}

func TestRun_RescheduleAndCancelOverRESTMoveTheSlotAndPublishEachEventOnce(t *testing.T) {
	addr, stop, done, fake := startRun(t)
	defer func() {
		stop()
		assert.NoError(t, <-done)
	}()
	base := "http://" + addr
	patchHdr := map[string]string{"Content-Type": "application/merge-patch+json", "X-User-ID": "alice", "X-Correlation-ID": "corr-7"}
	tue := nextTuesday10()
	wed := tue.AddDate(0, 0, 1)
	one := `,"relatedParty":[{"id":"TECH-001","role":"technician"}]`

	code, body := call(t, http.MethodPost, base+appts, slotBody(tue, one))
	require.Equal(t, http.StatusCreated, code, body)
	var created struct{ ID string }
	require.NoError(t, json.Unmarshal([]byte(body), &created))

	code, body = callAs(t, http.MethodPatch, base+appts+"/"+created.ID, slotBody(wed, ""), patchHdr)
	require.Equal(t, http.StatusOK, code, body)
	assert.Contains(t, body, wed.Format(time.RFC3339))

	code, body = call(t, http.MethodPost, base+appts, slotBody(tue, one))
	require.Equal(t, http.StatusCreated, code, "the old slot is free after the reschedule: %s", body)
	code, body = call(t, http.MethodPost, base+appts, slotBody(wed, one))
	require.Equal(t, http.StatusConflict, code, "the new slot is held by the moved appointment: %s", body)

	code, body = callAs(t, http.MethodPatch, base+appts+"/"+created.ID, `{"status":"cancelled"}`, patchHdr)
	require.Equal(t, http.StatusOK, code, body)
	assert.Contains(t, body, `"status":"cancelled"`)
	code, body = call(t, http.MethodPost, base+appts, slotBody(wed, one))
	require.Equal(t, http.StatusCreated, code, "the cancelled slot is bookable again: %s", body)
	var rebooked struct {
		RelatedEntity []struct{ ID, Role string }
	}
	require.NoError(t, json.Unmarshal([]byte(body), &rebooked))
	var rebookedWorkOrder string
	for _, e := range rebooked.RelatedEntity {
		if e.Role == "workOrder" {
			rebookedWorkOrder = e.ID
		}
	}
	require.NotEmpty(t, rebookedWorkOrder)

	code, body = callAs(t, http.MethodPatch, base+appts+"/"+created.ID, slotBody(tue, ""), patchHdr)
	require.Equal(t, http.StatusConflict, code, "a cancelled appointment does not move: %s", body)

	code, body = callAs(t, http.MethodPatch, base+orders+"/"+rebookedWorkOrder,
		`{"relatedParty":[{"id":"TECH-002","role":"technician"}]}`, patchHdr)
	require.Equal(t, http.StatusOK, code, "the work order is reassigned: %s", body)
	assert.Contains(t, body, `"id":"TECH-002","role":"technician"`)

	require.Eventually(t, func() bool { return len(fake.snapshot()) == 12 }, 30*time.Second, 50*time.Millisecond)
	var keys []string
	for _, e := range fake.snapshot() {
		keys = append(keys, e.Key)
	}
	assert.Equal(t, []string{
		"evt.appointment.booked", "evt.workorder.created", "evt.appointment.rescheduled", "evt.workorder.rescheduled",
		"evt.appointment.booked", "evt.workorder.created", "evt.appointment.cancelled", "evt.workorder.cancelled",
		"evt.appointment.booked", "evt.workorder.created", "evt.workorder.assigned", "evt.appointment.reassigned",
	}, keys)
	assert.Equal(t, "corr-7", fake.snapshot()[2].Correlation)
}

func TestRun_StartsTheOutboxPruner(t *testing.T) {
	ran := make(chan time.Duration, 1)
	orig, origInterval := runOutboxPruner, outboxPruneInterval
	runOutboxPruner = func(ctx context.Context, p *outbox.Pruner) { ran <- 0; <-ctx.Done() }
	defer func() { runOutboxPruner, outboxPruneInterval = orig, origInterval }()

	_, stop, done, _ := startRun(t)
	select {
	case <-ran:
	case <-time.After(30 * time.Second):
		t.Fatal("the pruner was not started")
	}
	stop()
	assert.NoError(t, <-done)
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

	err = run(context.Background(), envOf(map[string]string{"DB_URL": "postgres://unreachable.invalid/db", "RABBITMQ_URL": brokerURL, "APPOINTMENT_OUTBOX_RETENTION": "soon"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "APPOINTMENT_OUTBOX_RETENTION")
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
	t.Setenv("AUTH_ISSUER_URL", testIssuer.URL)
	t.Setenv("AUTH_AUDIENCE", apiauthtest.Audience)
	t.Setenv("APP_ENV", "test")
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
