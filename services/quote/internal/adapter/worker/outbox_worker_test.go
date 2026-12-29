package worker_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/quote/internal/adapter/repository"
	"tmf/services/quote/internal/adapter/worker"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

type MockPublisher struct{ mock.Mock }

func (m *MockPublisher) Publish(ctx context.Context, exchange, routingKey string, payload any) error {
	return m.Called(ctx, exchange, routingKey, payload).Error(0)
}

func (m *MockPublisher) PublishToQueue(ctx context.Context, queueName string, correlationID string, body any) error {
	return m.Called(ctx, queueName, correlationID, body).Error(0)
}

func (m *MockPublisher) DeclareTopicExchange(name string, durable, autoDelete, internal, noWait bool) error {
	return m.Called(name, durable, autoDelete, internal, noWait).Error(0)
}

func (m *MockPublisher) Close() error { return m.Called().Error(0) }

func testDBURL() string { return os.Getenv("DB_URL") }

// closePool closes db's connection pool; closing twice is harmless.
func closePool(db *gorm.DB) {
	if db == nil {
		return
	}
	if sqlDB, err := db.DB(); err == nil && sqlDB != nil {
		_ = sqlDB.Close()
	}
}

// setupDB migrates the test database and returns a handle whose pool is closed with the test.
func setupDB(t *testing.T) *gorm.DB {
	t.Helper()
	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", testDBURL())
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	_ = m.Up()
	db, err := gorm.Open(gormPostgres.Open(testDBURL()), &gorm.Config{})
	require.NoError(t, err)
	t.Cleanup(func() { closePool(db) })
	return db
}

// seedOutbox empties outbox_events and inserts n PENDING events with increasing created_at.
func seedOutbox(t *testing.T, db *gorm.DB, n int) []repository.OutboxTable {
	t.Helper()
	require.NoError(t, db.Exec("DELETE FROM outbox_events").Error)
	base := time.Now().UTC().Add(-time.Hour)
	events := make([]repository.OutboxTable, n)
	for i := range events {
		events[i] = repository.OutboxTable{
			ID: uuid.NewString(), Topic: fmt.Sprintf("evt.relay.%d", i), Payload: []byte(`{}`),
			Status: "PENDING", CreatedAt: base.Add(time.Duration(i) * time.Second),
		}
		require.NoError(t, db.Create(&events[i]).Error)
	}
	return events
}

func statusOf(t *testing.T, db *gorm.DB, id string) string {
	t.Helper()
	var status string
	require.NoError(t, db.Model(&repository.OutboxTable{}).Where("id = ?", id).Select("status").Scan(&status).Error)
	return status
}

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLogs routes the default slog logger to a buffer until the test ends. It swaps the
// process-wide default, so no test in this package may be parallel.
func captureLogs(t *testing.T) *syncBuffer {
	t.Helper()
	out := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(out, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return out
}

func TestOutboxWorker_StartRelaysPendingEventsUntilStopped(t *testing.T) {
	db := setupDB(t)
	events := seedOutbox(t, db, 1)
	pub := new(MockPublisher)
	pub.On("Publish", mock.Anything, "ex.test", "evt.relay.0", mock.Anything).Return(nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); worker.NewOutboxWorker(db, pub, "ex.test").Start(ctx) }()

	require.Eventually(t, func() bool { return statusOf(t, db, events[0].ID) == "PUBLISHED" }, 10*time.Second, 50*time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after its context ended")
	}
	pub.AssertExpectations(t)
}

func TestOutboxWorker_ProcessEvents(t *testing.T) {
	t.Run("no pending events publishes nothing", func(t *testing.T) {
		db := setupDB(t)
		seedOutbox(t, db, 0)
		pub := new(MockPublisher)
		worker.NewOutboxWorker(db, pub, "ex").ProcessEvents(context.Background())
		pub.AssertNotCalled(t, "Publish", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("a failing publish leaves the event pending and does not abort the batch", func(t *testing.T) {
		db := setupDB(t)
		events := seedOutbox(t, db, 1)
		logs := captureLogs(t)
		errPublish := errors.New("injected publish failure")
		pub := new(MockPublisher)
		pub.On("Publish", mock.Anything, "ex", mock.Anything, mock.Anything).Return(errPublish)

		worker.NewOutboxWorker(db, pub, "ex").ProcessEvents(context.Background())

		assert.Contains(t, logs.String(), "Failed to publish event")
		assert.NotContains(t, logs.String(), "Outbox worker error")
		assert.Equal(t, "PENDING", statusOf(t, db, events[0].ID))
	})

	t.Run("a closed database is logged", func(t *testing.T) {
		bad, err := gorm.Open(gormPostgres.Open(testDBURL()), &gorm.Config{})
		require.NoError(t, err)
		closePool(bad)
		logs := captureLogs(t)
		pub := new(MockPublisher)

		worker.NewOutboxWorker(bad, pub, "ex").ProcessEvents(context.Background())

		pub.AssertNotCalled(t, "Publish", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
		assert.Contains(t, logs.String(), "Outbox worker error")
	})

	t.Run("a failing select publishes nothing", func(t *testing.T) {
		db := setupDB(t)
		errQuery := errors.New("injected query failure")
		require.NoError(t, db.Callback().Query().Before("gorm:query").Register("fail:query", func(tx *gorm.DB) { _ = tx.AddError(errQuery) }))
		logs := captureLogs(t)
		pub := new(MockPublisher)

		worker.NewOutboxWorker(db, pub, "ex").ProcessEvents(context.Background())

		pub.AssertNotCalled(t, "Publish", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
		assert.Contains(t, logs.String(), errQuery.Error())
	})

	t.Run("a failing status update rolls the batch back", func(t *testing.T) {
		db := setupDB(t)
		events := seedOutbox(t, db, 1)
		errUpdate := errors.New("injected update failure")
		require.NoError(t, db.Callback().Update().Before("gorm:update").Register("fail:update", func(tx *gorm.DB) { _ = tx.AddError(errUpdate) }))
		logs := captureLogs(t)
		pub := new(MockPublisher)
		pub.On("Publish", mock.Anything, "ex", mock.Anything, mock.Anything).Return(nil)

		worker.NewOutboxWorker(db, pub, "ex").ProcessEvents(context.Background())

		assert.Equal(t, "PENDING", statusOf(t, setupDB(t), events[0].ID), "published again later: at-least-once")
		assert.Contains(t, logs.String(), errUpdate.Error())
	})
}

// While one worker is publishing a claimed event, a second worker polling the same table must
// skip it (FOR UPDATE SKIP LOCKED) instead of publishing it again.
func TestOutboxWorker_ConcurrentWorkersDoNotDoublePublish(t *testing.T) {
	db := setupDB(t)
	events := seedOutbox(t, db, 1)

	inPublish, release := make(chan struct{}), make(chan struct{})
	var bCalls atomic.Int32
	pubA, pubB := new(MockPublisher), new(MockPublisher)
	pubA.On("Publish", mock.Anything, "ex", mock.Anything, mock.Anything).
		Run(func(mock.Arguments) { close(inPublish); <-release }).Return(nil)
	pubB.On("Publish", mock.Anything, "ex", mock.Anything, mock.Anything).
		Run(func(mock.Arguments) { bCalls.Add(1) }).Return(nil)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); worker.NewOutboxWorker(db, pubA, "ex").ProcessEvents(context.Background()) }()
	<-inPublish

	bDone := make(chan struct{})
	go func() { defer close(bDone); worker.NewOutboxWorker(db, pubB, "ex").ProcessEvents(context.Background()) }()
	select {
	case <-bDone:
	case <-time.After(5 * time.Second):
		t.Error("second worker blocked on a row the first one had claimed instead of skipping it")
	}
	assert.Zero(t, bCalls.Load())

	close(release)
	wg.Wait()
	<-bDone
	assert.Equal(t, "PUBLISHED", statusOf(t, db, events[0].ID))
}

// A poll takes the oldest ten pending events, in created_at order, and leaves the rest.
func TestOutboxWorker_BatchKeepsLimitAndOrder(t *testing.T) {
	db := setupDB(t)
	events := seedOutbox(t, db, 12)

	var published []string
	pub := new(MockPublisher)
	pub.On("Publish", mock.Anything, "ex", mock.Anything, mock.Anything).
		Run(func(a mock.Arguments) { published = append(published, a.String(2)) }).Return(nil)
	worker.NewOutboxWorker(db, pub, "ex").ProcessEvents(context.Background())

	require.Len(t, published, 10)
	for i, topic := range published {
		assert.Equal(t, events[i].Topic, topic, "oldest first")
	}
	assert.Equal(t, "PENDING", statusOf(t, db, events[10].ID))
}

// Shutdown during a batch stops it before the next event; what was already published is recorded.
func TestOutboxWorker_ShutdownStopsBatchAndKeepsPublished(t *testing.T) {
	db := setupDB(t)
	events := seedOutbox(t, db, 3)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pub := new(MockPublisher)
	pub.On("Publish", mock.Anything, "ex", mock.Anything, mock.Anything).
		Run(func(mock.Arguments) { cancel() }).Return(nil).Once()
	worker.NewOutboxWorker(db, pub, "ex").ProcessEvents(ctx)

	pub.AssertNumberOfCalls(t, "Publish", 1)
	assert.Equal(t, "PUBLISHED", statusOf(t, db, events[0].ID))
	assert.Equal(t, "PENDING", statusOf(t, db, events[1].ID))
}

// The confirmation of an erase goes to privacy.events, and is published with a context that holds no
// identity whatever the relay's own context carries (the broker layer copies X-User-ID, user and
// Authorization from the context into the headers); a stop of the relay still cancels it.
func TestOutboxWorker_TheErasureConfirmationGoesToPrivacyEventsWithoutAnyIdentity(t *testing.T) {
	db := setupDB(t)
	events := seedOutbox(t, db, 2)
	require.NoError(t, db.Exec(`UPDATE outbox_events SET topic = ? WHERE id = ?`, erasure.ConfirmationRoutingKey, events[0].ID).Error)
	customer := "auth0|cust-" + uuid.NewString()
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, customer)
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyUser, customer)
	ctx = context.WithValue(ctx, rabbitmq.Key(rabbitmq.HeaderUserID), customer)
	ctx = context.WithValue(ctx, rabbitmq.Key(rabbitmq.HeaderUser), customer)
	ctx = context.WithValue(ctx, rabbitmq.Key(rabbitmq.HeaderAuthorization), "Bearer "+customer)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	identity := []any{rabbitmq.ContextKeyUserID, rabbitmq.ContextKeyUser, rabbitmq.Key(rabbitmq.HeaderUserID),
		rabbitmq.Key(rabbitmq.HeaderUser), rabbitmq.Key(rabbitmq.HeaderAuthorization)}
	pub := new(MockPublisher)
	var bareCtx context.Context
	pub.On("Publish", mock.Anything, "privacy.events", erasure.ConfirmationRoutingKey, mock.Anything).
		Run(func(args mock.Arguments) { bareCtx = args.Get(0).(context.Context) }).Return(nil).Once()
	pub.On("Publish", mock.Anything, "ex", events[1].Topic, mock.Anything).Return(nil).Once()

	worker.NewOutboxWorker(db, pub, "ex").ProcessEvents(ctx)

	pub.AssertExpectations(t)
	require.NotNil(t, bareCtx)
	for _, k := range identity {
		assert.Nil(t, bareCtx.Value(k), "the confirmation is published without %v", k)
	}
	assert.Equal(t, "PUBLISHED", statusOf(t, db, events[0].ID))
	assert.Equal(t, "PUBLISHED", statusOf(t, db, events[1].ID))
}

func TestOutboxWorker_AStopOfTheRelayCancelsTheConfirmationPublish(t *testing.T) {
	db := setupDB(t)
	events := seedOutbox(t, db, 1)
	require.NoError(t, db.Exec(`UPDATE outbox_events SET topic = ? WHERE id = ?`, erasure.ConfirmationRoutingKey, events[0].ID).Error)
	ctx, cancel := context.WithCancel(context.Background())
	pub := new(MockPublisher)
	var seen error
	pub.On("Publish", mock.Anything, "privacy.events", erasure.ConfirmationRoutingKey, mock.Anything).
		Run(func(args mock.Arguments) {
			cancel()
			select {
			case <-args.Get(0).(context.Context).Done():
			case <-time.After(5 * time.Second):
				seen = errors.New("the publish context was not cancelled")
			}
		}).Return(nil)

	worker.NewOutboxWorker(db, pub, "ex").ProcessEvents(ctx)

	assert.NoError(t, seen)
}
