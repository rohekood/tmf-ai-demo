package worker_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/services/product-catalog-management/internal/adapter/publisher"
	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/adapter/worker"
	"tmf/services/product-catalog-management/internal/core/domain"
)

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

func cleanOutbox(t *testing.T) {
	t.Helper()
	truncate := func() { require.NoError(t, sharedDB.Exec("TRUNCATE TABLE outbox_events").Error) }
	truncate()
	t.Cleanup(truncate)
}

func TestOutboxWorker_ProcessBatch_EmptyOutboxPublishesNothing(t *testing.T) {
	cleanOutbox(t)
	mockPub := new(MockRabbitMQPublisher) // no expectations: any Publish call fails the test
	w := worker.NewOutboxWorker(sharedDB, publisher.NewRabbitMQPublisher(mockPub, "ex"))

	w.ProcessBatch(context.Background())

	mockPub.AssertNotCalled(t, "Publish", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

func TestOutboxWorker_ProcessBatch_FetchErrorIsLoggedAndNothingPublished(t *testing.T) {
	cleanOutbox(t)
	logs := captureLog(t)
	mockPub := new(MockRabbitMQPublisher)
	w := worker.NewOutboxWorker(sharedDB, publisher.NewRabbitMQPublisher(mockPub, "ex"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	w.ProcessBatch(ctx)

	assert.Contains(t, logs.String(), "error processing outbox batch")
	assert.Contains(t, logs.String(), context.Canceled.Error())
	mockPub.AssertNotCalled(t, "Publish", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

func TestOutboxWorker_ProcessBatch_ForwardsUserAndNeverReplaysAStoredAuthorization(t *testing.T) {
	cleanOutbox(t)
	mockPub := new(MockRabbitMQPublisher)
	w := worker.NewOutboxWorker(sharedDB, publisher.NewRabbitMQPublisher(mockPub, "ex"))
	headers, err := json.Marshal(map[string]string{"user": "alice", "Authorization": "Bearer tok"})
	require.NoError(t, err)
	event := &repository.OutboxEventModel{RoutingKey: "evt.x", Payload: json.RawMessage(`{}`), Headers: headers, Status: repository.StatusPending}
	require.NoError(t, sharedDB.Create(event).Error)
	mockPub.On("Publish", mock.MatchedBy(func(ctx context.Context) bool {
		// A row written before GAP-012 may still hold a token: it must not reach the broker.
		return ctx.Value(domain.UserContextKey) == "alice" && ctx.Value(domain.AuthContextKey) == nil
	}), "ex", "evt.x", mock.Anything).Return(nil).Once()

	w.ProcessBatch(context.Background())

	mockPub.AssertExpectations(t)
	var stored repository.OutboxEventModel
	require.NoError(t, sharedDB.First(&stored, "id = ?", event.ID).Error)
	assert.Equal(t, repository.StatusPublished, stored.Status)
}

func TestOutboxWorker_ProcessBatch_StatusUpdateFailureIsLogged(t *testing.T) {
	cleanOutbox(t)
	logs := captureLog(t)
	// A private connection pool whose backend the publish step terminates, so the status update
	// after publishing (and the commit) fails.
	db, err := gorm.Open(gormPostgres.Open(sharedConn+"&application_name=outbox-victim"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })

	mockPub := new(MockRabbitMQPublisher)
	w := worker.NewOutboxWorker(db, publisher.NewRabbitMQPublisher(mockPub, "ex"))
	event := &repository.OutboxEventModel{RoutingKey: "evt.y", Payload: json.RawMessage(`{}`), Status: repository.StatusPending}
	require.NoError(t, sharedDB.Create(event).Error)
	mockPub.On("Publish", mock.Anything, "ex", "evt.y", mock.Anything).
		Run(func(mock.Arguments) {
			require.NoError(t, sharedDB.Exec(
				"SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name = 'outbox-victim'").Error)
		}).Return(nil).Once()

	w.ProcessBatch(context.Background())

	assert.Contains(t, logs.String(), "failed to update status for outbox event")
	assert.Contains(t, logs.String(), "error committing outbox batch")
	var stored repository.OutboxEventModel
	require.NoError(t, sharedDB.First(&stored, "id = ?", event.ID).Error)
	assert.Equal(t, repository.StatusPending, stored.Status, "status must stay pending so the event is retried")
}

// A shutdown that arrives right after a successful publish must still record
// the result (the save is detached from the cancelled context), otherwise the
// event would be published a second time on restart.
func TestOutboxWorker_ProcessBatch_CancelAfterPublishStillSavesPublished(t *testing.T) {
	cleanOutbox(t)
	mockPub := new(MockRabbitMQPublisher)
	w := worker.NewOutboxWorker(sharedDB, publisher.NewRabbitMQPublisher(mockPub, "ex"))
	event := &repository.OutboxEventModel{RoutingKey: "evt.z", Payload: json.RawMessage(`{}`), Status: repository.StatusPending}
	require.NoError(t, sharedDB.Create(event).Error)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mockPub.On("Publish", mock.Anything, "ex", "evt.z", mock.Anything).
		Run(func(mock.Arguments) { cancel() }).Return(nil).Once()

	w.ProcessBatch(ctx)

	var stored repository.OutboxEventModel
	require.NoError(t, sharedDB.First(&stored, "id = ?", event.ID).Error)
	assert.Equal(t, repository.StatusPublished, stored.Status)
	assert.NotNil(t, stored.ProcessedAt)
}

// A publish that fails only because shutdown cancelled it is not a rejection:
// the event stays pending and no attempt is counted.
func TestOutboxWorker_ProcessBatch_PublishInterruptedByShutdownKeepsEventPending(t *testing.T) {
	cleanOutbox(t)
	logs := captureLog(t)
	mockPub := new(MockRabbitMQPublisher)
	w := worker.NewOutboxWorker(sharedDB, publisher.NewRabbitMQPublisher(mockPub, "ex"))
	event := &repository.OutboxEventModel{RoutingKey: "evt.i", Payload: json.RawMessage(`{}`), Status: repository.StatusPending}
	require.NoError(t, sharedDB.Create(event).Error)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mockPub.On("Publish", mock.Anything, "ex", "evt.i", mock.Anything).
		Run(func(mock.Arguments) { cancel() }).Return(context.Canceled).Once()

	w.ProcessBatch(ctx)

	assert.Contains(t, logs.String(), "interrupted by shutdown")
	var stored repository.OutboxEventModel
	require.NoError(t, sharedDB.First(&stored, "id = ?", event.ID).Error)
	assert.Equal(t, repository.StatusPending, stored.Status)
	assert.Zero(t, stored.Attempts)
}

// Cancelling mid-batch stops before the next event: it is neither published nor touched.
func TestOutboxWorker_ProcessBatch_CancelMidBatchLeavesRestPending(t *testing.T) {
	cleanOutbox(t)
	mockPub := new(MockRabbitMQPublisher)
	w := worker.NewOutboxWorker(sharedDB, publisher.NewRabbitMQPublisher(mockPub, "ex"))
	var ids []string
	for _, key := range []string{"evt.1", "evt.2", "evt.3"} {
		e := &repository.OutboxEventModel{RoutingKey: key, Payload: json.RawMessage(`{}`), Status: repository.StatusPending}
		require.NoError(t, sharedDB.Create(e).Error)
		ids = append(ids, e.ID)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mockPub.On("Publish", mock.Anything, "ex", "evt.1", mock.Anything).
		Run(func(mock.Arguments) { cancel() }).Return(nil).Once()

	w.ProcessBatch(ctx)

	mockPub.AssertNumberOfCalls(t, "Publish", 1)
	statuses := map[string]repository.OutboxEventStatus{}
	var all []repository.OutboxEventModel
	require.NoError(t, sharedDB.Find(&all).Error)
	for _, e := range all {
		statuses[e.ID] = e.Status
	}
	assert.Equal(t, repository.StatusPublished, statuses[ids[0]])
	assert.Equal(t, repository.StatusPending, statuses[ids[1]])
	assert.Equal(t, repository.StatusPending, statuses[ids[2]])
}

func loadEvent(t *testing.T, id string) repository.OutboxEventModel {
	t.Helper()
	var e repository.OutboxEventModel
	require.NoError(t, sharedDB.First(&e, "id = ?", id).Error)
	return e
}

// A failed publish is retried once its backoff has elapsed, and then succeeds.
func TestOutboxWorker_ProcessBatch_FailedPublishIsRetriedAfterBackoff(t *testing.T) {
	cleanOutbox(t)
	mockPub := new(MockRabbitMQPublisher)
	w := worker.NewOutboxWorker(sharedDB, publisher.NewRabbitMQPublisher(mockPub, "ex"))
	w.SetRetryPolicy(3, func(int) time.Duration { return time.Hour })
	event := &repository.OutboxEventModel{RoutingKey: "evt.r", Payload: json.RawMessage(`{}`), Status: repository.StatusPending}
	require.NoError(t, sharedDB.Create(event).Error)
	mockPub.On("Publish", mock.Anything, "ex", "evt.r", mock.Anything).Return(assert.AnError).Once()

	w.ProcessBatch(context.Background())

	failed := loadEvent(t, event.ID)
	assert.Equal(t, repository.StatusFailed, failed.Status)
	assert.Equal(t, 1, failed.Attempts)
	require.NotNil(t, failed.NextAttemptAt)
	assert.True(t, failed.NextAttemptAt.After(time.Now().Add(30*time.Minute)))

	// Not due yet: no publish attempt.
	w.ProcessBatch(context.Background())
	mockPub.AssertNumberOfCalls(t, "Publish", 1)

	// Make it due, and let the publish succeed.
	require.NoError(t, sharedDB.Exec("UPDATE outbox_events SET next_attempt_at = NOW() - interval '1 second'").Error)
	mockPub.On("Publish", mock.Anything, "ex", "evt.r", mock.Anything).Return(nil).Once()
	w.ProcessBatch(context.Background())

	published := loadEvent(t, event.ID)
	assert.Equal(t, repository.StatusPublished, published.Status)
	assert.NotNil(t, published.ProcessedAt)
	assert.Nil(t, published.NextAttemptAt)
	mockPub.AssertNumberOfCalls(t, "Publish", 2)
}

// After the attempt cap the event is DEAD (terminal) and is never polled again.
func TestOutboxWorker_ProcessBatch_EventBecomesDeadAfterMaxAttempts(t *testing.T) {
	cleanOutbox(t)
	logs := captureLog(t)
	mockPub := new(MockRabbitMQPublisher)
	w := worker.NewOutboxWorker(sharedDB, publisher.NewRabbitMQPublisher(mockPub, "ex"))
	w.SetRetryPolicy(3, func(int) time.Duration { return 0 })
	event := &repository.OutboxEventModel{RoutingKey: "evt.d", Payload: json.RawMessage(`{}`), Status: repository.StatusPending}
	require.NoError(t, sharedDB.Create(event).Error)
	mockPub.On("Publish", mock.Anything, "ex", "evt.d", mock.Anything).Return(assert.AnError).Times(3)

	for i := 0; i < 3; i++ {
		w.ProcessBatch(context.Background())
	}

	dead := loadEvent(t, event.ID)
	assert.Equal(t, repository.StatusDead, dead.Status)
	assert.Equal(t, 3, dead.Attempts)
	assert.Nil(t, dead.NextAttemptAt)
	assert.Contains(t, logs.String(), `msg="outbox event is dead"`)
	assert.Contains(t, logs.String(), "attempts=3")

	w.ProcessBatch(context.Background())
	mockPub.AssertNumberOfCalls(t, "Publish", 3)
}

// FAILED rows written before next_attempt_at existed (NULL) are due immediately.
func TestOutboxWorker_ProcessBatch_LegacyFailedEventWithoutNextAttemptIsRetried(t *testing.T) {
	cleanOutbox(t)
	mockPub := new(MockRabbitMQPublisher)
	w := worker.NewOutboxWorker(sharedDB, publisher.NewRabbitMQPublisher(mockPub, "ex"))
	event := &repository.OutboxEventModel{RoutingKey: "evt.l", Payload: json.RawMessage(`{}`), Status: repository.StatusFailed}
	require.NoError(t, sharedDB.Create(event).Error)
	mockPub.On("Publish", mock.Anything, "ex", "evt.l", mock.Anything).Return(nil).Once()

	w.ProcessBatch(context.Background())

	assert.Equal(t, repository.StatusPublished, loadEvent(t, event.ID).Status)
}

func TestRetryBackoff_DoublesFromBaseAndIsCapped(t *testing.T) {
	assert.Equal(t, 5*time.Second, worker.RetryBackoff(1))
	assert.Equal(t, 10*time.Second, worker.RetryBackoff(2))
	assert.Equal(t, 20*time.Second, worker.RetryBackoff(3))
	assert.Equal(t, 5*time.Minute, worker.RetryBackoff(7))
	assert.Equal(t, 5*time.Minute, worker.RetryBackoff(50))
}

// Start must return promptly once its context is cancelled, even with work
// pending, and must not touch the outbox afterwards.
func TestOutboxWorker_Start_CancelledContextStopsPromptly(t *testing.T) {
	cleanOutbox(t)
	mockPub := new(MockRabbitMQPublisher) // no expectations: nothing may be published
	w := worker.NewOutboxWorker(sharedDB, publisher.NewRabbitMQPublisher(mockPub, "ex"))
	event := &repository.OutboxEventModel{RoutingKey: "evt.s", Payload: json.RawMessage(`{}`), Status: repository.StatusPending}
	require.NoError(t, sharedDB.Create(event).Error)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Start(ctx)
	}()

	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Start did not return promptly after context cancellation")
	}
	mockPub.AssertNotCalled(t, "Publish", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	var stored repository.OutboxEventModel
	require.NoError(t, sharedDB.First(&stored, "id = ?", event.ID).Error)
	assert.Equal(t, repository.StatusPending, stored.Status)
}

func TestOutboxWorker_ProcessBatch_BeginErrorIsLogged(t *testing.T) {
	cleanOutbox(t)
	logs := captureLog(t)
	db, err := gorm.Open(gormPostgres.Open(sharedConn), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())
	mockPub := new(MockRabbitMQPublisher)
	w := worker.NewOutboxWorker(db, publisher.NewRabbitMQPublisher(mockPub, "ex"))

	w.ProcessBatch(context.Background())

	assert.Contains(t, logs.String(), "error processing outbox batch")
	mockPub.AssertNotCalled(t, "Publish", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}
