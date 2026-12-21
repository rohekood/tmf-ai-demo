package worker_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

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

func setupDB(t *testing.T) *gorm.DB {
	dbURL := os.Getenv("DB_URL")
	if dbURL == "" {
		dbURL = "postgres://backstage:backstage@localhost:5432/backstage?sslmode=disable"
	}

	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", dbURL)
	require.NoError(t, err)
	_ = m.Up()

	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	return db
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
		dbBad, _ := gorm.Open(gormPostgres.Open("postgres://backstage:backstage@localhost:5432/backstage?sslmode=disable"), &gorm.Config{})
		dbSQL, _ := dbBad.DB()
		_ = dbSQL.Close()

		wBad := worker.NewOutboxWorker(dbBad, new(MockPublisher), exchangeName)
		ctx, cancel := context.WithCancel(context.Background())
		go wBad.Start(ctx)
		time.Sleep(600 * time.Millisecond)
		cancel()
	})
}

func TestOutboxWorker_ProcessEvents_DBFailures(t *testing.T) {
	errInjected := errors.New("injected db failure")
	failOn := func(t *testing.T, db *gorm.DB, kind string) {
		t.Helper()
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
		pub := new(MockPublisher)

		worker.NewOutboxWorker(db, pub, "ex.test").ProcessEvents(context.Background())

		pub.AssertNotCalled(t, "Publish", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("a failing status update rolls the transaction back and leaves the event pending", func(t *testing.T) {
		db := setupDB(t)
		evtID := uuid.New().String()
		require.NoError(t, db.Create(&repository.OutboxTable{
			ID: evtID, Topic: "t", Payload: []byte(`{"a":1}`), Status: "PENDING", CreatedAt: time.Now().UTC(),
		}).Error)
		t.Cleanup(func() { db.Delete(&repository.OutboxTable{}, "id = ?", evtID) })
		failOn(t, db, "update")
		pub := new(MockPublisher)
		// Other tests may leave pending rows behind, so accept any topic.
		pub.On("Publish", mock.Anything, "ex.test", mock.Anything, mock.Anything).Return(nil)

		worker.NewOutboxWorker(db, pub, "ex.test").ProcessEvents(context.Background())

		// The first pending row aborts the pass, which may be a leftover from another test.
		pub.AssertCalled(t, "Publish", mock.Anything, "ex.test", mock.Anything, mock.Anything)
		var status string
		require.NoError(t, setupDB(t).Model(&repository.OutboxTable{}).Where("id = ?", evtID).Select("status").Scan(&status).Error)
		assert.Equal(t, "PENDING", status)
	})
}
