package worker_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"os"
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
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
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

	assert.Contains(t, logs.String(), "Error processing outbox batch")
	assert.Contains(t, logs.String(), context.Canceled.Error())
	mockPub.AssertNotCalled(t, "Publish", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

func TestOutboxWorker_ProcessBatch_ForwardsUserAndAuthorizationHeaders(t *testing.T) {
	cleanOutbox(t)
	mockPub := new(MockRabbitMQPublisher)
	w := worker.NewOutboxWorker(sharedDB, publisher.NewRabbitMQPublisher(mockPub, "ex"))
	headers, err := json.Marshal(map[string]string{"user": "alice", "Authorization": "Bearer tok"})
	require.NoError(t, err)
	event := &repository.OutboxEventModel{RoutingKey: "evt.x", Payload: json.RawMessage(`{}`), Headers: headers, Status: repository.StatusPending}
	require.NoError(t, sharedDB.Create(event).Error)
	mockPub.On("Publish", mock.MatchedBy(func(ctx context.Context) bool {
		return ctx.Value(domain.UserContextKey) == "alice" && ctx.Value(domain.AuthContextKey) == "Bearer tok"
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
	// A private connection the publish step closes, so the status update after publishing fails.
	db, err := gorm.Open(gormPostgres.Open(sharedConn), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })

	mockPub := new(MockRabbitMQPublisher)
	w := worker.NewOutboxWorker(db, publisher.NewRabbitMQPublisher(mockPub, "ex"))
	event := &repository.OutboxEventModel{RoutingKey: "evt.y", Payload: json.RawMessage(`{}`), Status: repository.StatusPending}
	require.NoError(t, sharedDB.Create(event).Error)
	mockPub.On("Publish", mock.Anything, "ex", "evt.y", mock.Anything).
		Run(func(mock.Arguments) { require.NoError(t, sqlDB.Close()) }).Return(nil).Once()

	w.ProcessBatch(context.Background())

	assert.Contains(t, logs.String(), "Failed to update status for outbox event")
	var stored repository.OutboxEventModel
	require.NoError(t, sharedDB.First(&stored, "id = ?", event.ID).Error)
	assert.Equal(t, repository.StatusPending, stored.Status, "status must stay pending so the event is retried")
}

// A shutdown that arrives while an event is being published must reach the
// status update: it fails with the cancelled context instead of writing to
// the database, and the event stays pending so it is retried on restart.
func TestOutboxWorker_ProcessBatch_CancelDuringPublishStopsStatusUpdate(t *testing.T) {
	cleanOutbox(t)
	logs := captureLog(t)
	mockPub := new(MockRabbitMQPublisher)
	w := worker.NewOutboxWorker(sharedDB, publisher.NewRabbitMQPublisher(mockPub, "ex"))
	event := &repository.OutboxEventModel{RoutingKey: "evt.z", Payload: json.RawMessage(`{}`), Status: repository.StatusPending}
	require.NoError(t, sharedDB.Create(event).Error)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mockPub.On("Publish", mock.Anything, "ex", "evt.z", mock.Anything).
		Run(func(mock.Arguments) { cancel() }).Return(nil).Once()

	w.ProcessBatch(ctx)

	assert.Contains(t, logs.String(), "Failed to update status for outbox event")
	assert.Contains(t, logs.String(), context.Canceled.Error())
	var stored repository.OutboxEventModel
	require.NoError(t, sharedDB.First(&stored, "id = ?", event.ID).Error)
	assert.Equal(t, repository.StatusPending, stored.Status, "cancelled save must not write")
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
