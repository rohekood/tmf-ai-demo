package postgres

import (
	"context"
	"log/slog"
	"os"
	"testing"
	"time"
	"tmf/services/customer-management/internal/domain"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func seedPendingEvent(t *testing.T, key string) *domain.OutboxEvent {
	t.Helper()
	db, _ := setupTestDB(t)
	require.NoError(t, db.Exec("TRUNCATE TABLE outbox_events").Error)
	event := &domain.OutboxEvent{
		ID: uuid.New().String(), RoutingKey: key, Payload: []byte(`{"foo":"bar"}`),
		Status: "PENDING", CreatedAt: time.Now(),
	}
	require.NoError(t, NewOutboxRepository(db).Save(asTx(context.Background(), db), event))
	return event
}

func statusOf(t *testing.T, id string) string {
	t.Helper()
	var e outboxEventModel
	require.NoError(t, sharedDB.First(&e, "id = ?", id).Error)
	return e.Status
}

// A payload the database returns that is not valid JSON must be skipped, not published.
func TestOutboxWorker_SkipsUnparsablePayload(t *testing.T) {
	event := seedPendingEvent(t, "test.bad.payload")
	db := failingDB(t, "query", "never-matches")
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("corrupt:payload", func(tx *gorm.DB) {
		if events, ok := tx.Statement.Dest.(*[]outboxEventModel); ok {
			for i := range *events {
				(*events)[i].Payload = []byte(`{not json`)
			}
		}
	}))

	pub := new(MockPublisher)
	worker := NewOutboxWorker(NewOutboxRepository(db), pub, slog.New(slog.NewTextHandler(os.Stdout, nil)))
	worker.processEvents(context.Background())

	pub.AssertNotCalled(t, "Publish", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	assert.Equal(t, "PENDING", statusOf(t, event.ID))
}

// When the event is published but cannot be marked, it stays pending (and is retried).
func TestOutboxWorker_MarkAsProcessedFailure(t *testing.T) {
	event := seedPendingEvent(t, "test.mark.fail")
	db := failingDB(t, "update", "outbox_events")

	pub := new(MockPublisher)
	pub.On("Publish", mock.Anything, "customer.events", "test.mark.fail", mock.Anything).Return(nil)
	worker := NewOutboxWorker(NewOutboxRepository(db), pub, slog.New(slog.NewTextHandler(os.Stdout, nil)))
	worker.processEvents(context.Background())

	pub.AssertExpectations(t)
	assert.Equal(t, "PENDING", statusOf(t, event.ID))
}

func TestOutboxWorker_Start_StopsOnContextAndSignal(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewOutboxRepository(db)
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	for name, stop := range map[string]func(w *OutboxWorker, cancel context.CancelFunc){
		"context": func(_ *OutboxWorker, cancel context.CancelFunc) { cancel() },
		"signal":  func(w *OutboxWorker, _ context.CancelFunc) { w.Stop() },
	} {
		t.Run(name, func(t *testing.T) {
			worker := NewOutboxWorker(repo, new(MockPublisher), logger)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			go func() {
				worker.Start(ctx)
				close(done)
			}()
			stop(worker, cancel)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("worker did not stop")
			}
		})
	}
}

// The polling loop publishes pending events on its ticker without being driven by hand.
func TestOutboxWorker_Start_PublishesPendingOnTick(t *testing.T) {
	event := seedPendingEvent(t, "test.tick")
	pub := new(MockPublisher)
	pub.On("Publish", mock.Anything, "customer.events", "test.tick", mock.Anything).Return(nil)
	worker := NewOutboxWorker(NewOutboxRepository(sharedDB), pub, slog.New(slog.NewTextHandler(os.Stdout, nil)))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		worker.Start(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	assert.Eventually(t, func() bool { return statusOf(t, event.ID) == "PUBLISHED" },
		10*time.Second, 50*time.Millisecond)
}
