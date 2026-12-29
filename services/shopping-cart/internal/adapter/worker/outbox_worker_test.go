package worker_test

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/shopping-cart/internal/adapter/repository"
	"tmf/services/shopping-cart/internal/adapter/worker"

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

type MockPublisher struct {
	mock.Mock
}

func (m *MockPublisher) Publish(ctx context.Context, exchange, routingKey string, payload any) error {
	args := m.Called(ctx, exchange, routingKey, payload)
	return args.Error(0)
}

func (m *MockPublisher) PublishToQueue(ctx context.Context, queueName string, correlationID string, body any) error {
	args := m.Called(ctx, queueName, correlationID, body)
	return args.Error(0)
}

func (m *MockPublisher) DeclareTopicExchange(name string, durable, autoDelete, internal, noWait bool) error {
	args := m.Called(name, durable, autoDelete, internal, noWait)
	return args.Error(0)
}

func (m *MockPublisher) Close() error {
	args := m.Called()
	return args.Error(0)
}

func testDBURL() string {
	if dbURL := os.Getenv("DB_URL"); dbURL != "" {
		return dbURL
	}
	return "postgres://backstage:backstage@localhost:5432/backstage?sslmode=disable"
}

// closePool closes db's connection pool; closing twice is harmless.
func closePool(db *gorm.DB) {
	if db == nil {
		return
	}
	if sqlDB, err := db.DB(); err == nil && sqlDB != nil {
		_ = sqlDB.Close()
	}
}

func setupDB(t *testing.T) *gorm.DB {
	return setupDBFor(t, testDBURL())
}

// setupDBFor is setupDB against an explicit URL, so a test can tag its connections.
func setupDBFor(t *testing.T, dbURL string) *gorm.DB {
	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", dbURL)
	require.NoError(t, err)
	// migrate holds its own connection; leaking it exhausts max_connections under -count=N.
	t.Cleanup(func() { _, _ = m.Close() })
	_ = m.Up()

	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	// Every test opens its own pool; close it so repeated runs do not hit "too many clients" (53300).
	t.Cleanup(func() { closePool(db) })
	return db
}

// TestSetupDB_ClosesItsConnections guards the setupDB cleanups. Its connections carry a unique
// application_name, so the pg_stat_activity count is ours alone and cannot be skewed by tests
// running in parallel against the same database.
func TestSetupDB_ClosesItsConnections(t *testing.T) {
	appName := "setupdb-leak-" + uuid.NewString()
	u, err := url.Parse(testDBURL())
	require.NoError(t, err)
	q := u.Query()
	q.Set("application_name", appName)
	u.RawQuery = q.Encode()

	observer := setupDB(t) // untagged connection used only to count
	count := func() int {
		var n int
		require.NoError(t, observer.Raw("SELECT count(*) FROM pg_stat_activity WHERE application_name = ?", appName).Scan(&n).Error)
		return n
	}

	t.Run("open", func(t *testing.T) {
		db := setupDBFor(t, u.String())
		require.NoError(t, db.Exec("SELECT 1").Error)
		require.Positive(t, count(), "the tagged connections must be visible while open")
	})

	// The subtest's cleanups have run; the server drops closed sessions asynchronously.
	require.Eventually(t, func() bool { return count() == 0 }, 10*time.Second, 50*time.Millisecond,
		"setupDB leaked a pool or migrate connection")
}

func TestOutboxWorker(t *testing.T) {
	db := setupDB(t)
	mockPub := new(MockPublisher)
	exchangeName := "ex.test"

	w := worker.NewOutboxWorker(db, mockPub, exchangeName)

	t.Run("Should process pending events", func(t *testing.T) {
		evtID := uuid.New().String()
		err := db.Create(&repository.OutboxTable{
			ID:        evtID,
			Topic:     "test-topic",
			Payload:   []byte(`{"foo":"bar"}`),
			Status:    "PENDING",
			CreatedAt: time.Now().UTC(),
		}).Error
		require.NoError(t, err)

		mockPub.On("Publish", mock.Anything, exchangeName, mock.Anything, mock.Anything).Return(nil).Maybe()

		ctx, cancel := context.WithCancel(context.Background())
		go w.Start(ctx)
		time.Sleep(2 * time.Second)
		cancel()

		var status string
		err = db.Model(&repository.OutboxTable{}).Where("id = ?", evtID).Select("status").Scan(&status).Error
		require.NoError(t, err)
		assert.Equal(t, "PUBLISHED", status)

		mockPub.AssertExpectations(t)
	})

	t.Run("Should handle no pending events", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		go w.Start(ctx)
		time.Sleep(600 * time.Millisecond)
		cancel()
	})

	t.Run("Should handle publish error", func(t *testing.T) {
		evtID := uuid.New().String()
		db.Create(&repository.OutboxTable{
			ID:        evtID,
			Topic:     "test-topic",
			Payload:   []byte(`{"foo":"bar"}`),
			Status:    "PENDING",
			CreatedAt: time.Now().UTC(),
		})

		mockPub2 := new(MockPublisher)
		mockPub2.On("Publish", mock.Anything, exchangeName, mock.Anything, mock.Anything).Return(os.ErrPermission)
		w2 := worker.NewOutboxWorker(db, mockPub2, exchangeName)

		ctx, cancel := context.WithCancel(context.Background())
		go w2.Start(ctx)
		time.Sleep(2 * time.Second)
		cancel()

		var status string
		db.Model(&repository.OutboxTable{}).Where("id = ?", evtID).Select("status").Scan(&status)
		assert.Equal(t, "PENDING", status)
	})

	t.Run("Should handle DB error", func(t *testing.T) {
		dbBad, err := gorm.Open(gormPostgres.Open(testDBURL()), &gorm.Config{})
		// Close on every path, including a failed open that still returns a handle.
		t.Cleanup(func() { closePool(dbBad) })
		require.NoError(t, err)
		closePool(dbBad)

		logs := captureLogs(t)
		pub := new(MockPublisher) // no expectations: any Publish call panics and fails the test
		// One synchronous pass instead of Start plus a sleep: deterministic.
		worker.NewOutboxWorker(dbBad, pub, exchangeName).ProcessEvents(context.Background())

		pub.AssertNotCalled(t, "Publish", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
		assert.Contains(t, logs.String(), "Outbox worker error")
	})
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

// captureLogs routes the default slog logger to a buffer until the test ends.
//
// It swaps the process-wide slog default, so it is NOT safe with t.Parallel: parallel tests would
// see each other's logs (and restore the wrong logger). No test in this package is parallel; if
// one becomes so, inject a logger into the worker instead of using this helper.
func captureLogs(t *testing.T) *syncBuffer {
	t.Helper()
	out := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(out, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return out
}

func TestOutboxWorker_ProcessEvents_DBFailures(t *testing.T) {
	errQuery := errors.New("injected query failure")
	errUpdate := errors.New("injected update failure")
	// failOn makes every statement of kind fail with a distinct error, so a log assertion on that
	// error proves which in-callback path of processEvents logged it.
	failOn := func(t *testing.T, db *gorm.DB, kind string) {
		t.Helper()
		errInjected := errUpdate
		if kind == "query" {
			errInjected = errQuery
		}
		fn := func(tx *gorm.DB) { _ = tx.AddError(errInjected) }
		var err error
		if kind == "query" {
			err = db.Callback().Query().Before("gorm:query").Register("fail:query", fn)
		} else {
			err = db.Callback().Update().Before("gorm:update").Register("fail:update", fn)
		}
		require.NoError(t, err)
	}

	t.Run("a failing select publishes nothing", func(t *testing.T) {
		db := setupDB(t)
		failOn(t, db, "query")
		logs := captureLogs(t)
		pub := new(MockPublisher)

		worker.NewOutboxWorker(db, pub, "ex.test").ProcessEvents(context.Background())

		pub.AssertNotCalled(t, "Publish", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
		assert.Contains(t, logs.String(), "Outbox worker error")
		assert.Contains(t, logs.String(), errQuery.Error())
	})

	t.Run("a failing status update rolls the transaction back and leaves the event pending", func(t *testing.T) {
		db := setupDB(t)
		evtID := uuid.New().String()
		require.NoError(t, db.Create(&repository.OutboxTable{
			ID: evtID, Topic: "t", Payload: []byte(`{"a":1}`), Status: "PENDING", CreatedAt: time.Now().UTC(),
		}).Error)
		t.Cleanup(func() { db.Delete(&repository.OutboxTable{}, "id = ?", evtID) })
		failOn(t, db, "update")
		logs := captureLogs(t)
		pub := new(MockPublisher)
		// Other tests may leave pending rows behind, so accept any topic.
		pub.On("Publish", mock.Anything, "ex.test", mock.Anything, mock.Anything).Return(nil)

		worker.NewOutboxWorker(db, pub, "ex.test").ProcessEvents(context.Background())

		// The first pending row aborts the pass, which may be a leftover from another test.
		pub.AssertCalled(t, "Publish", mock.Anything, "ex.test", mock.Anything, mock.Anything)
		var status string
		require.NoError(t, setupDB(t).Model(&repository.OutboxTable{}).Where("id = ?", evtID).Select("status").Scan(&status).Error)
		assert.Equal(t, "PENDING", status)
		assert.Contains(t, logs.String(), "Outbox worker error")
		assert.Contains(t, logs.String(), errUpdate.Error())
	})

	t.Run("a failing publish is logged and does not fail the transaction", func(t *testing.T) {
		db := setupDB(t)
		evtID := uuid.New().String()
		require.NoError(t, db.Create(&repository.OutboxTable{
			ID: evtID, Topic: "t", Payload: []byte(`{"a":1}`), Status: "PENDING", CreatedAt: time.Now().UTC(),
		}).Error)
		t.Cleanup(func() { db.Delete(&repository.OutboxTable{}, "id = ?", evtID) })
		logs := captureLogs(t)
		errPublish := errors.New("injected publish failure")
		pub := new(MockPublisher)
		pub.On("Publish", mock.Anything, "ex.test", mock.Anything, mock.Anything).Return(errPublish)

		worker.NewOutboxWorker(db, pub, "ex.test").ProcessEvents(context.Background())

		assert.Contains(t, logs.String(), "Failed to publish event")
		assert.Contains(t, logs.String(), errPublish.Error())
		assert.NotContains(t, logs.String(), "Outbox worker error", "a publish failure leaves the event pending without aborting the batch")
		var status string
		require.NoError(t, setupDB(t).Model(&repository.OutboxTable{}).Where("id = ?", evtID).Select("status").Scan(&status).Error)
		assert.Equal(t, "PENDING", status)
	})
}

// The confirmation of an erase goes to privacy.events with the correlation id and nothing else, whatever the
// stored row holds: the publisher copies the user keys of its context into the message headers, and
// the confirmation must never name or address a person. Every other topic keeps its stored headers.
func TestOutboxWorker_PublishesTheErasureConfirmationToPrivacyEventsWithTheCorrelationIDOnly(t *testing.T) {
	db := setupDB(t)
	pub := new(MockPublisher)
	var confirmationCtx, otherCtx context.Context
	pub.On("Publish", mock.Anything, erasure.ConfirmationExchange, erasure.ConfirmationRoutingKey, mock.Anything).
		Run(func(args mock.Arguments) { confirmationCtx = args.Get(0).(context.Context) }).Return(nil)
	pub.On("Publish", mock.Anything, "ex.test", "evt.cart.session.updated", mock.Anything).
		Run(func(args mock.Arguments) { otherCtx = args.Get(0).(context.Context) }).Return(nil)
	pub.On("Publish", mock.Anything, "ex.test", mock.Anything, mock.Anything).Return(nil).Maybe()
	w := worker.NewOutboxWorker(db, pub, "ex.test")
	stored := []byte(`{"user":"cust-1","X-User-ID":"cust-1","X-Correlation-ID":"corr-1","Authorization":"Bearer secret"}`)
	confirmation, other := uuid.NewString(), uuid.NewString()
	require.NoError(t, db.Create(&repository.OutboxTable{
		ID: confirmation, Topic: erasure.ConfirmationRoutingKey, Headers: stored,
		Payload: []byte(`{"customerRef":"r","service":"shopping-cart","outcome":"erased","erasedAt":"2026-12-29T10:00:00Z"}`),
		Status:  "PENDING", CreatedAt: time.Now().UTC(),
	}).Error)
	require.NoError(t, db.Create(&repository.OutboxTable{
		ID: other, Topic: "evt.cart.session.updated", Headers: stored, Payload: []byte(`{}`), Status: "PENDING", CreatedAt: time.Now().UTC(),
	}).Error)

	for range 5 {
		w.ProcessEvents(context.Background())
	}

	for _, id := range []string{confirmation, other} {
		var status string
		require.NoError(t, db.Model(&repository.OutboxTable{}).Where("id = ?", id).Select("status").Scan(&status).Error)
		assert.Equal(t, "PUBLISHED", status)
	}
	require.NotNil(t, confirmationCtx)
	assert.Equal(t, "corr-1", confirmationCtx.Value(rabbitmq.Key(rabbitmq.HeaderCorrelationID)))
	for name, key := range map[string]any{
		"X-User-ID": rabbitmq.Key(rabbitmq.HeaderUserID), "user": rabbitmq.Key(rabbitmq.HeaderUser),
		"Authorization": rabbitmq.Key(rabbitmq.HeaderAuthorization), "typed user id": rabbitmq.ContextKeyUserID, "typed user": rabbitmq.ContextKeyUser,
	} {
		assert.Nil(t, confirmationCtx.Value(key), name)
	}
	require.NotNil(t, otherCtx)
	assert.Equal(t, "cust-1", otherCtx.Value(rabbitmq.Key(rabbitmq.HeaderUserID)), "other topics relay the stored user")
	assert.Nil(t, otherCtx.Value(rabbitmq.Key(rabbitmq.HeaderAuthorization)))
}

// A confirmation row without headers, or with headers that are not a JSON object, is published without any.
func TestOutboxWorker_ConfirmationWithoutUsableHeaders(t *testing.T) {
	for name, headers := range map[string][]byte{"none": nil, "garbage": []byte(`[1]`), "no correlation id": []byte(`{"user":"u"}`)} {
		t.Run(name, func(t *testing.T) {
			db := setupDB(t)
			pub := new(MockPublisher)
			var got context.Context
			pub.On("Publish", mock.Anything, erasure.ConfirmationExchange, erasure.ConfirmationRoutingKey, mock.Anything).
				Run(func(args mock.Arguments) { got = args.Get(0).(context.Context) }).Return(nil)
			pub.On("Publish", mock.Anything, "ex.test", mock.Anything, mock.Anything).Return(nil).Maybe()
			w := worker.NewOutboxWorker(db, pub, "ex.test")
			require.NoError(t, db.Create(&repository.OutboxTable{
				ID: uuid.NewString(), Topic: erasure.ConfirmationRoutingKey, Headers: headers,
				Payload: []byte(`{"customerRef":"r"}`), Status: "PENDING", CreatedAt: time.Now().UTC(),
			}).Error)

			for range 5 {
				w.ProcessEvents(context.Background())
			}

			require.NotNil(t, got)
			assert.Nil(t, got.Value(rabbitmq.Key(rabbitmq.HeaderUserID)))
			assert.Nil(t, got.Value(rabbitmq.Key(rabbitmq.HeaderCorrelationID)))
		})
	}
}
