package worker_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/order-decomposition/internal/adapter/repository"
	"tmf/services/order-decomposition/internal/adapter/worker"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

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

// While one worker is publishing a claimed event, a second worker polling the same table must
// skip it (FOR UPDATE SKIP LOCKED) instead of publishing it again. The first worker is held
// inside its publish, so the overlap is deterministic rather than timing dependent.
func TestOutboxWorker_ConcurrentWorkersDoNotDoublePublish(t *testing.T) {
	db := setupDB(t)
	events := seedOutbox(t, db, 1)

	inPublish := make(chan struct{})
	release := make(chan struct{})
	var aCalls, bCalls atomic.Int32
	pubA, pubB := new(MockPublisher), new(MockPublisher)
	pubA.On("Publish", mock.Anything, "ex", mock.Anything, mock.Anything).
		Run(func(mock.Arguments) { aCalls.Add(1); close(inPublish); <-release }).Return(nil)
	pubB.On("Publish", mock.Anything, "ex", mock.Anything, mock.Anything).
		Run(func(mock.Arguments) { bCalls.Add(1) }).Return(nil)
	wA, wB := worker.NewOutboxWorker(db, pubA, "ex"), worker.NewOutboxWorker(db, pubB, "ex")

	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); wA.ProcessEvents(context.Background()) }()
	<-inPublish

	// A holds the row lock: B must claim nothing and must not wait for the lock.
	bDone := make(chan struct{})
	go func() { defer close(bDone); wB.ProcessEvents(context.Background()) }()
	select {
	case <-bDone:
	case <-time.After(5 * time.Second):
		t.Error("second worker blocked on a row the first one had claimed instead of skipping it")
	}
	assert.Zero(t, bCalls.Load(), "second worker published a row the first one had claimed")
	assert.Equal(t, "PENDING", statusOf(t, db, events[0].ID), "the status is committed only after the publish")

	close(release)
	wg.Wait()
	<-bDone
	assert.Equal(t, "PUBLISHED", statusOf(t, db, events[0].ID))
	assert.EqualValues(t, 1, aCalls.Load())
	assert.Zero(t, bCalls.Load())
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
	for i, e := range events {
		want := "PUBLISHED"
		if i >= 10 {
			want = "PENDING"
		}
		assert.Equal(t, want, statusOf(t, db, e.ID), "event %d", i)
	}
}

// Shutdown during a batch stops it before the next event; what was already published is still
// recorded, the rest stays PENDING.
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
	assert.Equal(t, "PENDING", statusOf(t, db, events[2].ID))
}

// The relay re-attaches only the allow-listed identity and correlation keys of a stored row
// (docs/design/01 s.4.2): an Authorization stored by an earlier version, or any other key, is
// not replayed, and a row without or with unreadable headers still publishes.
func TestOutboxWorker_RelaysOnlyAllowListedHeaders(t *testing.T) {
	db := setupDB(t)
	cases := []struct {
		name    string
		stored  string
		wantKey map[string]string
	}{
		{"allow-listed keys", `{"user":"u","X-User-ID":"u","X-Correlation-ID":"c"}`,
			map[string]string{"user": "u", "X-User-ID": "u", "X-Correlation-ID": "c"}},
		{"Authorization and unknown keys are dropped", `{"user":"u","Authorization":"Bearer secret","authorization":"x","other":"y"}`,
			map[string]string{"user": "u"}},
		{"unreadable headers", `"not an object"`, map[string]string{}},
		{"no headers", ``, map[string]string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			events := seedOutbox(t, db, 1)
			if tc.stored != "" {
				require.NoError(t, db.Exec("UPDATE outbox_events SET headers = ?::jsonb WHERE id = ?", tc.stored, events[0].ID).Error)
			}
			var got context.Context
			pub := new(MockPublisher)
			pub.On("Publish", mock.Anything, "ex", mock.Anything, mock.Anything).
				Run(func(a mock.Arguments) { got = a.Get(0).(context.Context) }).Return(nil)

			worker.NewOutboxWorker(db, pub, "ex").ProcessEvents(context.Background())

			require.NotNil(t, got, "the event was not published")
			for _, k := range []string{"user", "X-User-ID", "X-Correlation-ID", "Authorization", "authorization", "other"} {
				v, _ := got.Value(rabbitmq.Key(k)).(string)
				assert.Equal(t, tc.wantKey[k], v, "context value %q", k)
			}
			assert.Equal(t, "PUBLISHED", statusOf(t, db, events[0].ID))
		})
	}
}
