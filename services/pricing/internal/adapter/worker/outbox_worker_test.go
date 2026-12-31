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
	"tmf/services/pricing/internal/adapter/repository"
	"tmf/services/pricing/internal/adapter/worker"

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

// pendingConfirmation parks every other pending row (other tests leave some behind) and stores one
// erasure confirmation and one ordinary event, both PENDING, the ordinary one with the customer's
// identity in its headers.
func pendingConfirmation(t *testing.T, db *gorm.DB, customer string) (confirmation, ordinary string) {
	t.Helper()
	require.NoError(t, db.Exec(`UPDATE outbox_events SET status = 'PUBLISHED' WHERE status = 'PENDING'`).Error)
	confirmation, ordinary = uuid.NewString(), uuid.NewString()
	now := time.Now().UTC()
	require.NoError(t, db.Create(&repository.OutboxTable{ID: confirmation, Topic: erasure.ConfirmationRoutingKey, Payload: []byte(`{"customerRef":"x"}`), Status: "PENDING", CreatedAt: now}).Error)
	require.NoError(t, db.Create(&repository.OutboxTable{ID: ordinary, Topic: "cmd.cart.price.update", Payload: []byte(`{"a":1}`), Status: "PENDING", CreatedAt: now.Add(time.Millisecond),
		Headers: []byte(`{"X-User-ID":"` + customer + `"}`)}).Error)
	return confirmation, ordinary
}

// The confirmation of an erase goes to privacy.events, and is published with a context that holds no
// identity whatever the relay's own context carries (the broker layer copies X-User-ID, user and
// Authorization from the context into the headers); an ordinary event goes to the service's exchange
// with its stored identity as before.
func TestOutboxWorker_TheErasureConfirmationGoesToPrivacyEventsWithoutAnyIdentity(t *testing.T) {
	db := setupDB(t)
	customer := "cust-" + uuid.NewString()
	confirmation, ordinary := pendingConfirmation(t, db, customer)
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, customer)
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyUser, customer)
	ctx = context.WithValue(ctx, rabbitmq.Key(rabbitmq.HeaderAuthorization), "Bearer "+customer)
	pub := new(MockPublisher)
	var bareCtx, ordinaryCtx context.Context
	pub.On("Publish", mock.Anything, "privacy.events", erasure.ConfirmationRoutingKey, mock.Anything).
		Run(func(args mock.Arguments) { bareCtx = args.Get(0).(context.Context) }).Return(nil).Once()
	pub.On("Publish", mock.Anything, "ex", "cmd.cart.price.update", mock.Anything).
		Run(func(args mock.Arguments) { ordinaryCtx = args.Get(0).(context.Context) }).Return(nil).Once()

	worker.NewOutboxWorker(db, pub, "ex").ProcessEvents(ctx)

	pub.AssertExpectations(t)
	for _, k := range []any{rabbitmq.ContextKeyUserID, rabbitmq.ContextKeyUser, rabbitmq.Key(rabbitmq.HeaderAuthorization), rabbitmq.Key(rabbitmq.HeaderUserID)} {
		assert.Nil(t, bareCtx.Value(k), "the confirmation is published without %v", k)
	}
	assert.Equal(t, customer, ordinaryCtx.Value(rabbitmq.Key(rabbitmq.HeaderUserID)), "an ordinary event keeps its stored identity")
	for _, id := range []string{confirmation, ordinary} {
		var status string
		require.NoError(t, db.Model(&repository.OutboxTable{}).Where("id = ?", id).Select("status").Scan(&status).Error)
		assert.Equal(t, "PUBLISHED", status)
	}
}

func TestOutboxWorker_AStopOfTheRelayCancelsTheConfirmationPublish(t *testing.T) {
	db := setupDB(t)
	pendingConfirmation(t, db, "cust-"+uuid.NewString())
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

// A row the erase scrubbed (DEAD) is never selected by the relay.
func TestOutboxWorker_NeverRelaysADeadRow(t *testing.T) {
	db := setupDB(t)
	require.NoError(t, db.Exec(`UPDATE outbox_events SET status = 'PUBLISHED' WHERE status = 'PENDING'`).Error)
	id := uuid.NewString()
	require.NoError(t, db.Create(&repository.OutboxTable{ID: id, Topic: "t", Payload: []byte(`{"redacted":true}`), Status: "DEAD", CreatedAt: time.Now().UTC()}).Error)
	pub := new(MockPublisher)

	worker.NewOutboxWorker(db, pub, "ex").ProcessEvents(context.Background())

	pub.AssertNotCalled(t, "Publish", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}
