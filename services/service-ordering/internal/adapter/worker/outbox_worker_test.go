package worker_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/service-ordering/internal/adapter/repository"
	"tmf/services/service-ordering/internal/adapter/worker"
)

// published is one Publish call.
type published struct {
	Exchange, Key string
	Body          string
	User, Corr    any
	Auth          any
	Mandatory     bool
}

// fakePub is a rabbitmq.Publisher that records Publish calls; hook runs inside each call and its
// result is the call's error.
type fakePub struct {
	mu    sync.Mutex
	calls []published
	hook  func(key string) error
}

func (f *fakePub) Publish(ctx context.Context, exchange, key string, body any) error {
	raw, _ := json.Marshal(body)
	f.mu.Lock()
	f.calls = append(f.calls, published{
		Exchange: exchange, Key: key, Body: string(raw),
		User: ctx.Value(rabbitmq.Key(rabbitmq.HeaderUserID)), Corr: ctx.Value(rabbitmq.Key(rabbitmq.HeaderCorrelationID)),
		Auth: ctx.Value(rabbitmq.Key(rabbitmq.HeaderAuthorization)),
		// rabbitmq.isMandatory is unexported and its context key is a private type, so the mark is
		// read from the context's description, which names the key type.
		Mandatory: strings.Contains(fmt.Sprint(ctx), "rabbitmq.mandatoryKey"),
	})
	f.mu.Unlock()
	if f.hook != nil {
		return f.hook(key)
	}
	return nil
}
func (f *fakePub) PublishToQueue(context.Context, string, string, any) error { return nil }
func (f *fakePub) DeclareTopicExchange(string, bool, bool, bool, bool) error { return nil }
func (f *fakePub) Close() error                                              { return nil }

func (f *fakePub) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// lockedBuffer is a goroutine-safe log sink.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func captureLog(t *testing.T) *lockedBuffer {
	t.Helper()
	buf := &lockedBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

func add(t *testing.T, db *gorm.DB, key string, status repository.OutboxEventStatus, headers string) *repository.OutboxEventModel {
	t.Helper()
	e := &repository.OutboxEventModel{RoutingKey: key, Payload: []byte(`{"k":"` + key + `"}`), Status: status}
	if headers != "" {
		e.Headers = []byte(headers)
	}
	require.NoError(t, db.Create(e).Error)
	return e
}

func load(t *testing.T, db *gorm.DB, id string) repository.OutboxEventModel {
	t.Helper()
	var e repository.OutboxEventModel
	require.NoError(t, db.First(&e, "id = ?", id).Error)
	return e
}

func newWorker(t *testing.T) (*worker.OutboxWorker, *fakePub, *gorm.DB) {
	t.Helper()
	db := newDB(t)
	pub := &fakePub{}
	return worker.NewOutboxWorker(db, pub, "ex.domain.workforce"), pub, db
}

func TestProcessBatch_PublishesToTheExchangeWithUserAndCorrelationHeaders(t *testing.T) {
	w, pub, db := newWorker(t)
	e := add(t, db, "evt.service.specification.created", repository.StatusPending,
		`{"X-User-ID":"alice","X-Correlation-ID":"corr-9","Authorization":"Bearer tok","extra":"x"}`)

	w.ProcessBatch(context.Background())

	require.Equal(t, 1, pub.count())
	got := pub.calls[0]
	assert.Equal(t, "ex.domain.workforce", got.Exchange)
	assert.Equal(t, "evt.service.specification.created", got.Key)
	assert.JSONEq(t, `{"k":"evt.service.specification.created"}`, got.Body, "the payload goes out as is, not re-encoded as a string")
	assert.Equal(t, "alice", got.User)
	assert.Equal(t, "corr-9", got.Corr)
	assert.Nil(t, got.Auth, "a stored Authorization is never replayed")
	stored := load(t, db, e.ID)
	assert.Equal(t, repository.StatusPublished, stored.Status)
	assert.NotNil(t, stored.ProcessedAt)
}

func TestProcessBatch_RowWithoutOrWithUnparseableHeadersStillPublishes(t *testing.T) {
	w, pub, db := newWorker(t)
	logs := captureLog(t)
	add(t, db, "evt.none", repository.StatusPending, "")
	add(t, db, "evt.bad", repository.StatusPending, `"not an object"`)

	w.ProcessBatch(context.Background())

	require.Equal(t, 2, pub.count())
	assert.Nil(t, pub.calls[0].User)
	assert.Nil(t, pub.calls[1].User)
	assert.Contains(t, logs.String(), "failed to unmarshal outbox event headers")
}

func TestProcessBatch_EmptyOutboxPublishesNothing(t *testing.T) {
	w, pub, _ := newWorker(t)
	w.ProcessBatch(context.Background())
	assert.Zero(t, pub.count())
}

func TestProcessBatch_FetchErrorIsLoggedAndNothingPublished(t *testing.T) {
	w, pub, db := newWorker(t)
	logs := captureLog(t)
	add(t, db, "evt.a", repository.StatusPending, "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	w.ProcessBatch(ctx)

	assert.Contains(t, logs.String(), "error processing outbox batch")
	assert.Zero(t, pub.count())
}

func TestProcessBatch_BeginErrorIsLogged(t *testing.T) {
	_, pub, db := newWorker(t)
	logs := captureLog(t)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())

	worker.NewOutboxWorker(db, pub, "ex").ProcessBatch(context.Background())

	assert.Contains(t, logs.String(), "error processing outbox batch")
	assert.Zero(t, pub.count())
}

// Two replicas polling at the same time must not publish the same event twice: rows a replica is
// publishing are claimed (FOR UPDATE SKIP LOCKED) and skipped by the other.
func TestProcessBatch_ConcurrentReplicasDoNotDoublePublish(t *testing.T) {
	wA, pubA, db := newWorker(t)
	pubB := &fakePub{}
	wB := worker.NewOutboxWorker(db, pubB, "ex")
	e := add(t, db, "evt.claim", repository.StatusPending, "")
	inPublish, release := make(chan struct{}), make(chan struct{})
	pubA.hook = func(string) error { close(inPublish); <-release; return nil }

	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); wA.ProcessBatch(context.Background()) }()
	<-inPublish

	wB.ProcessBatch(context.Background()) // A is mid-publish: the row is claimed, B sees nothing
	assert.Zero(t, pubB.count())

	close(release)
	wg.Wait()
	assert.Equal(t, repository.StatusPublished, load(t, db, e.ID).Status)
	assert.Equal(t, 1, pubA.count())
}

func TestProcessBatch_StatusUpdateFailureIsLoggedAndTheEventStaysPending(t *testing.T) {
	_, _, db := newWorker(t)
	logs := captureLog(t)
	// A private pool whose backend the publish step terminates, so the status save (and the
	// commit) fail.
	url := strings.Replace(adminURL, "/admin_db?", "/"+db.Migrator().CurrentDatabase()+"?", 1) + "&application_name=outbox-victim"
	victim, err := gorm.Open(gormPostgres.Open(url), repository.GormConfig())
	require.NoError(t, err)
	sqlDB, err := victim.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	pub := &fakePub{hook: func(string) error {
		return db.Exec("SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name = 'outbox-victim'").Error
	}}
	e := add(t, db, "evt.y", repository.StatusPending, "")

	worker.NewOutboxWorker(victim, pub, "ex").ProcessBatch(context.Background())

	assert.Contains(t, logs.String(), "failed to update status for outbox event")
	assert.Contains(t, logs.String(), "error committing outbox batch")
	assert.Equal(t, repository.StatusPending, load(t, db, e.ID).Status, "it is published again later (at least once)")
}

// A shutdown right after a successful publish must still record the result, or the event would
// be published a second time on restart.
func TestProcessBatch_CancelAfterPublishStillSavesPublished(t *testing.T) {
	w, pub, db := newWorker(t)
	e := add(t, db, "evt.z", repository.StatusPending, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pub.hook = func(string) error { cancel(); return nil }

	w.ProcessBatch(ctx)

	stored := load(t, db, e.ID)
	assert.Equal(t, repository.StatusPublished, stored.Status)
	assert.NotNil(t, stored.ProcessedAt)
}

// A publish that fails only because shutdown cancelled it is not a rejection: no attempt is counted.
func TestProcessBatch_PublishInterruptedByShutdownKeepsEventPending(t *testing.T) {
	w, pub, db := newWorker(t)
	logs := captureLog(t)
	e := add(t, db, "evt.i", repository.StatusPending, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pub.hook = func(string) error { cancel(); return context.Canceled }

	w.ProcessBatch(ctx)

	assert.Contains(t, logs.String(), "interrupted by shutdown")
	stored := load(t, db, e.ID)
	assert.Equal(t, repository.StatusPending, stored.Status)
	assert.Zero(t, stored.Attempts)
}

// Cancelling mid-batch stops before the next event: it is neither published nor touched.
func TestProcessBatch_CancelMidBatchLeavesTheRestPending(t *testing.T) {
	w, pub, db := newWorker(t)
	first := add(t, db, "evt.1", repository.StatusPending, "")
	second := add(t, db, "evt.2", repository.StatusPending, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pub.hook = func(string) error { cancel(); return nil }

	w.ProcessBatch(ctx)

	assert.Equal(t, 1, pub.count())
	assert.Equal(t, repository.StatusPublished, load(t, db, first.ID).Status)
	assert.Equal(t, repository.StatusPending, load(t, db, second.ID).Status)
}

// A failed publish is retried once its backoff has elapsed, and then succeeds.
func TestProcessBatch_FailedPublishIsRetriedAfterBackoff(t *testing.T) {
	w, pub, db := newWorker(t)
	w.SetRetryPolicy(3, func(int) time.Duration { return time.Hour })
	e := add(t, db, "evt.r", repository.StatusPending, "")
	pub.hook = func(string) error { return assert.AnError }

	w.ProcessBatch(context.Background())

	failed := load(t, db, e.ID)
	assert.Equal(t, repository.StatusFailed, failed.Status)
	assert.Equal(t, 1, failed.Attempts)
	require.NotNil(t, failed.NextAttemptAt)
	assert.True(t, failed.NextAttemptAt.After(time.Now().Add(30*time.Minute)))

	w.ProcessBatch(context.Background()) // not due yet
	assert.Equal(t, 1, pub.count())

	require.NoError(t, db.Exec("UPDATE outbox_events SET next_attempt_at = NOW() - interval '1 second'").Error)
	pub.hook = nil
	w.ProcessBatch(context.Background())

	published := load(t, db, e.ID)
	assert.Equal(t, repository.StatusPublished, published.Status)
	assert.Nil(t, published.NextAttemptAt)
	assert.Equal(t, 2, pub.count())
}

// After the attempt cap the event is DEAD (terminal) and is never polled again.
func TestProcessBatch_EventBecomesDeadAfterMaxAttempts(t *testing.T) {
	w, pub, db := newWorker(t)
	logs := captureLog(t)
	w.SetRetryPolicy(3, func(int) time.Duration { return 0 })
	e := add(t, db, "evt.d", repository.StatusPending, "")
	pub.hook = func(string) error { return assert.AnError }

	for i := 0; i < 3; i++ {
		w.ProcessBatch(context.Background())
	}

	dead := load(t, db, e.ID)
	assert.Equal(t, repository.StatusDead, dead.Status)
	assert.Equal(t, 3, dead.Attempts)
	assert.Nil(t, dead.NextAttemptAt)
	assert.Contains(t, logs.String(), `msg="outbox event is dead"`)

	w.ProcessBatch(context.Background())
	assert.Equal(t, 3, pub.count(), "a DEAD event is not polled")
}

// Events go out oldest first.
func TestProcessBatch_PublishesOldestFirst(t *testing.T) {
	w, pub, db := newWorker(t)
	add(t, db, "evt.first", repository.StatusPending, "")
	add(t, db, "evt.second", repository.StatusPending, "")
	add(t, db, "evt.done", repository.StatusPublished, "")

	w.ProcessBatch(context.Background())

	require.Equal(t, 2, pub.count())
	assert.Equal(t, "evt.first", pub.calls[0].Key)
	assert.Equal(t, "evt.second", pub.calls[1].Key)
}

func TestRetryBackoff_DoublesFromBaseAndIsCapped(t *testing.T) {
	assert.Equal(t, 5*time.Second, worker.RetryBackoff(1))
	assert.Equal(t, 10*time.Second, worker.RetryBackoff(2))
	assert.Equal(t, 20*time.Second, worker.RetryBackoff(3))
	assert.Equal(t, 5*time.Minute, worker.RetryBackoff(7))
	assert.Equal(t, 5*time.Minute, worker.RetryBackoff(50))
}

// DEAD events are surfaced as a structured error-level log with the count.
func TestReportDead_LogsCountAtErrorLevel(t *testing.T) {
	w, _, db := newWorker(t)
	logs := captureLog(t)

	w.ReportDead(context.Background())
	assert.NotContains(t, logs.String(), "dead", "nothing is logged while no event is DEAD")

	add(t, db, "evt.dead", repository.StatusDead, "")
	add(t, db, "evt.dead", repository.StatusDead, "")
	w.ReportDead(context.Background())

	assert.Contains(t, logs.String(), "ERROR")
	assert.Contains(t, logs.String(), "outbox has DEAD events")
	assert.Contains(t, logs.String(), "dead_count=2")
}

func TestReportDead_QueryErrorIsLogged(t *testing.T) {
	w, _, _ := newWorker(t)
	logs := captureLog(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	w.ReportDead(ctx)

	assert.Contains(t, logs.String(), "error counting DEAD outbox events")
}

// Start relays events as they arrive, reports DEAD events right away and on every interval, and
// returns when its context is cancelled.
func TestStart_RelaysReportsAndStops(t *testing.T) {
	w, pub, db := newWorker(t)
	logs := captureLog(t)
	w.SetPollInterval(10 * time.Millisecond)
	w.SetDeadReportInterval(20 * time.Millisecond)
	add(t, db, "evt.dead", repository.StatusDead, "")
	e := add(t, db, "evt.live", repository.StatusPending, "")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.Start(ctx) }()
	require.Eventually(t, func() bool {
		return load(t, db, e.ID).Status == repository.StatusPublished && strings.Count(logs.String(), "dead_count=1") >= 3
	}, 10*time.Second, 10*time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after its context was cancelled")
	}
	assert.Equal(t, 1, pub.count())
}

func TestProcessBatch_RoutedKeysGoToTheirOwnExchange(t *testing.T) {
	w, pub, db := newWorker(t)
	w.WithRoute("cmd.resource.", "ex.domain.resource")
	add(t, db, "evt.service.order.state.changed", repository.StatusPending, "")
	add(t, db, "cmd.resource.order.create", repository.StatusPending, "")
	add(t, db, "cmd.resource.order.cancel", repository.StatusPending, "")
	add(t, db, "cmd.service.order.create", repository.StatusPending, "")

	w.ProcessBatch(context.Background())

	got := map[string]string{}
	for _, c := range pub.calls {
		got[c.Key] = c.Exchange
	}
	assert.Equal(t, map[string]string{
		"evt.service.order.state.changed": "ex.domain.workforce",
		"cmd.resource.order.create":       "ex.domain.resource",
		"cmd.resource.order.cancel":       "ex.domain.resource",
		"cmd.service.order.create":        "ex.domain.workforce",
	}, got, "only the prefix is rerouted")
}

// A command to Resource Allocation is published mandatory (an unbound queue must not drop it);
// events and the erasure confirmation are not.
func TestProcessBatch_OnlyRoutedCommandsArePublishedMandatory(t *testing.T) {
	w, pub, db := newWorker(t)
	w.WithRoute("cmd.resource.", "ex.domain.resource")
	add(t, db, "cmd.resource.order.create", repository.StatusPending, "")
	add(t, db, "evt.service.order.state.changed", repository.StatusPending, "")
	add(t, db, erasure.ConfirmationRoutingKey, repository.StatusPending, "")

	w.ProcessBatch(context.Background())

	got := map[string]bool{}
	for _, c := range pub.calls {
		got[c.Key] = c.Mandatory
	}
	assert.Equal(t, map[string]bool{
		"cmd.resource.order.create":       true,
		"evt.service.order.state.changed": false,
		erasure.ConfirmationRoutingKey:    false,
	}, got)
}

// A mandatory publish the broker returns as unroutable is not sent: the row stays retryable with
// its attempts incremented and a backoff, so it goes out once the queue is bound.
func TestProcessBatch_UnroutableCommandStaysPendingWithBackoff(t *testing.T) {
	w, pub, db := newWorker(t)
	w.WithRoute("cmd.resource.", "ex.domain.resource")
	w.SetRetryPolicy(5, func(int) time.Duration { return time.Hour })
	e := add(t, db, "cmd.resource.order.create", repository.StatusPending, "")
	pub.hook = func(string) error { return fmt.Errorf("publish: %w", rabbitmq.ErrUnroutable) }

	w.ProcessBatch(context.Background())

	got := load(t, db, e.ID)
	assert.Equal(t, repository.StatusFailed, got.Status, "not PUBLISHED")
	assert.Nil(t, got.ProcessedAt)
	assert.Equal(t, 1, got.Attempts)
	require.NotNil(t, got.NextAttemptAt)
	assert.True(t, got.NextAttemptAt.After(time.Now().Add(30*time.Minute)))

	w.ProcessBatch(context.Background()) // backing off: not retried yet
	assert.Equal(t, 1, pub.count())
}

// The confirmation of an erase goes to privacy.events, where the completion ledger listens, and is
// not mandatory: the queue is bound by Customer Management, not by this service.
func TestProcessBatch_TheErasureConfirmationGoesToPrivacyEvents(t *testing.T) {
	w, pub, db := newWorker(t)
	add(t, db, erasure.ConfirmationRoutingKey, repository.StatusPending, "")

	w.ProcessBatch(context.Background())

	require.Len(t, pub.calls, 1)
	assert.Equal(t, erasure.ConfirmationExchange, pub.calls[0].Exchange)
	assert.Equal(t, erasure.ConfirmationRoutingKey, pub.calls[0].Key)
}
