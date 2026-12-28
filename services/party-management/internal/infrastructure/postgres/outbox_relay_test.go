package postgres

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tmf/services/party-management/internal/domain"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// seedOutbox empties outbox_events and inserts n PENDING events with increasing created_at.
func seedOutbox(t *testing.T, db *gorm.DB, n int) []domain.OutboxEvent {
	t.Helper()
	require.NoError(t, db.Exec("DELETE FROM outbox_events").Error)
	repo := NewOutboxRepository(db)
	base := time.Now().UTC().Add(-time.Hour)
	events := make([]domain.OutboxEvent, n)
	for i := range events {
		events[i] = domain.OutboxEvent{
			ID: uuid.NewString(), RoutingKey: fmt.Sprintf("evt.relay.%d", i), Payload: []byte(`{}`),
			Status: domain.StatusPending,
		}
		require.NoError(t, repo.Save(context.Background(), &events[i]))
		require.NoError(t, db.Exec("UPDATE outbox_events SET created_at = ? WHERE id = ?",
			base.Add(time.Duration(i)*time.Second), events[i].ID).Error)
	}
	return events
}

func outboxStatus(t *testing.T, db *gorm.DB, id string) string {
	t.Helper()
	var m outboxEventModel
	require.NoError(t, db.First(&m, "id = ?", id).Error)
	return m.Status
}

// While one worker is publishing a claimed event, a second worker polling the same table must
// skip it (FOR UPDATE SKIP LOCKED) instead of publishing it again. The first worker is held
// inside its publish, so the overlap is deterministic rather than timing dependent.
func TestOutboxWorker_ConcurrentWorkersDoNotDoublePublish(t *testing.T) {
	db, _ := setupTestDB(t)
	events := seedOutbox(t, db, 1)

	inPublish := make(chan struct{})
	release := make(chan struct{})
	var aCalls, bCalls atomic.Int32
	wA := NewOutboxWorker(NewOutboxRepository(db), &mockRabbitPublisher{publishFn: func(context.Context, string, string, any) error {
		aCalls.Add(1)
		close(inPublish)
		<-release
		return nil
	}})
	wB := NewOutboxWorker(NewOutboxRepository(db), &mockRabbitPublisher{publishFn: func(context.Context, string, string, any) error {
		bCalls.Add(1)
		return nil
	}})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); wA.processBatch(context.Background()) }()
	<-inPublish

	// A holds the row lock: B must claim nothing and must not wait for the lock.
	bDone := make(chan struct{})
	go func() { defer close(bDone); wB.processBatch(context.Background()) }()
	select {
	case <-bDone:
	case <-time.After(5 * time.Second):
		t.Error("second worker blocked on a row the first one had claimed instead of skipping it")
	}
	assert.Zero(t, bCalls.Load(), "second worker published a row the first one had claimed")
	assert.Equal(t, string(domain.StatusPending), outboxStatus(t, db, events[0].ID),
		"the status is committed only after the publish")

	close(release)
	wg.Wait()
	<-bDone
	assert.Equal(t, string(domain.StatusPublished), outboxStatus(t, db, events[0].ID))
	assert.EqualValues(t, 1, aCalls.Load())
	assert.Zero(t, bCalls.Load())
}

// A batch takes the oldest batchSize pending events in created_at order and leaves the rest.
func TestOutboxWorker_BatchKeepsLimitAndOrder(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewOutboxRepository(db)
	events := seedOutbox(t, db, 5)

	var published []string
	err := repo.Relay(context.Background(), 3, func(_ context.Context, e domain.OutboxEvent) error {
		published = append(published, e.RoutingKey)
		return nil
	})

	require.NoError(t, err)
	assert.Equal(t, []string{"evt.relay.0", "evt.relay.1", "evt.relay.2"}, published)
	for i, e := range events {
		want := domain.StatusPending
		if i < 3 {
			want = domain.StatusPublished
		}
		assert.Equal(t, string(want), outboxStatus(t, db, e.ID), "event %d", i)
	}
}

// Shutdown during a batch stops it before the next event; what was already published is still
// recorded, the rest stays PENDING.
func TestOutboxRepository_Relay_ShutdownStopsBatchAndKeepsPublished(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewOutboxRepository(db)
	events := seedOutbox(t, db, 3)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	err := repo.Relay(ctx, 10, func(context.Context, domain.OutboxEvent) error {
		calls++
		cancel()
		return nil
	})

	require.NoError(t, err)
	assert.Equal(t, 1, calls)
	assert.Equal(t, string(domain.StatusPublished), outboxStatus(t, db, events[0].ID))
	assert.Equal(t, string(domain.StatusPending), outboxStatus(t, db, events[1].ID))
	assert.Equal(t, string(domain.StatusPending), outboxStatus(t, db, events[2].ID))
}

// A failing claim query aborts the batch with its error and publishes nothing.
func TestOutboxRepository_Relay_ClaimErrorIsReturned(t *testing.T) {
	setupTestDB(t)
	f := newFaultDB(t)
	f.arm(fault{op: "query", table: "outbox_events"})

	err := NewOutboxRepository(f.DB).Relay(context.Background(), 10, func(context.Context, domain.OutboxEvent) error {
		t.Fatal("nothing may be published without a claimed batch")
		return nil
	})

	assert.Error(t, err)
}

func TestOutboxRepository_PruneOutbox_RemovesOnlyPublishedRowsOlderThanTheCutoff(t *testing.T) {
	db, _ := setupTestDB(t)
	events := seedOutbox(t, db, 4) // created an hour ago, one second apart, all PENDING
	setStatus := func(id string, status domain.OutboxEventStatus) {
		require.NoError(t, db.Exec("UPDATE outbox_events SET status = ? WHERE id = ?", status, id).Error)
	}
	setStatus(events[0].ID, domain.StatusPublished) // old and published: pruned
	setStatus(events[1].ID, domain.StatusFailed)    // old but FAILED: kept
	// events[2] stays PENDING: kept
	setStatus(events[3].ID, domain.StatusPublished)
	require.NoError(t, db.Exec("UPDATE outbox_events SET created_at = NOW() WHERE id = ?", events[3].ID).Error) // fresh: kept

	removed, err := NewOutboxRepository(db).PruneOutbox(context.Background(), time.Now().Add(-30*time.Minute))

	require.NoError(t, err)
	assert.EqualValues(t, 1, removed)
	var left []string
	require.NoError(t, db.Model(&outboxEventModel{}).Pluck("id", &left).Error)
	assert.ElementsMatch(t, []string{events[1].ID, events[2].ID, events[3].ID}, left)
}

func TestOutboxRepository_PruneOutbox_ReportsAFailure(t *testing.T) {
	f := newFaultDB(t)
	f.arm(fault{op: "delete", table: "outbox_events"})

	removed, err := NewOutboxRepository(f.DB).PruneOutbox(context.Background(), time.Now())

	assert.ErrorIs(t, err, errInjected)
	assert.Zero(t, removed)
}
