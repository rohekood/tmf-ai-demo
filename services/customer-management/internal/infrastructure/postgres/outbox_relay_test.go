package postgres

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tmf/services/customer-management/internal/domain"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func seedOutbox(t *testing.T, n int) []domain.OutboxEvent {
	t.Helper()
	require.NoError(t, sharedDB.Exec("TRUNCATE TABLE outbox_events").Error)
	repo := NewOutboxRepository(sharedDB)
	base := time.Now().UTC().Add(-time.Hour)
	events := make([]domain.OutboxEvent, n)
	for i := range events {
		events[i] = domain.OutboxEvent{
			ID: uuid.New().String(), RoutingKey: fmt.Sprintf("evt.relay.%d", i), Payload: []byte(`{}`),
			Status: "PENDING", CreatedAt: base.Add(time.Duration(i) * time.Second),
		}
		require.NoError(t, repo.Save(asTx(context.Background(), repo.db), &events[i]))
	}
	return events
}

// While one worker is publishing a claimed event, a second worker polling the same table must
// skip it (FOR UPDATE SKIP LOCKED) instead of publishing it again. The first worker is held
// inside its publish, so the overlap is deterministic rather than timing dependent.
func TestOutboxWorker_ConcurrentWorkersDoNotDoublePublish(t *testing.T) {
	events := seedOutbox(t, 1)
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	inPublish := make(chan struct{})
	release := make(chan struct{})
	var aCalls, bCalls atomic.Int32
	pubA := &funcPublisher{fn: func() error {
		aCalls.Add(1)
		close(inPublish)
		<-release
		return nil
	}}
	pubB := &funcPublisher{fn: func() error { bCalls.Add(1); return nil }}
	wA := NewOutboxWorker(NewOutboxRepository(sharedDB), pubA, logger)
	wB := NewOutboxWorker(NewOutboxRepository(sharedDB), pubB, logger)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); wA.processEvents(context.Background()) }()
	<-inPublish

	// A holds the row lock: B must claim nothing and must not wait for the lock.
	bDone := make(chan struct{})
	go func() { defer close(bDone); wB.processEvents(context.Background()) }()
	select {
	case <-bDone:
	case <-time.After(5 * time.Second):
		t.Error("second worker blocked on a row the first one had claimed instead of skipping it")
	}
	assert.Zero(t, bCalls.Load(), "second worker published a row the first one had claimed")
	assert.Equal(t, "PENDING", statusOf(t, events[0].ID), "the status is committed only after the publish")

	close(release)
	wg.Wait()
	<-bDone
	assert.Equal(t, "PUBLISHED", statusOf(t, events[0].ID))
	assert.EqualValues(t, 1, aCalls.Load())
	assert.Zero(t, bCalls.Load())
}

// A batch takes the oldest events in created_at order, at most the limit, and leaves the rest.
func TestOutboxWorker_BatchKeepsLimitAndOrder(t *testing.T) {
	repo := NewOutboxRepository(sharedDB)
	events := seedOutbox(t, 5)

	var published []string
	err := repo.Relay(context.Background(), 3, func(_ context.Context, e domain.OutboxEvent) error {
		published = append(published, e.RoutingKey)
		return nil
	})

	require.NoError(t, err)
	assert.Equal(t, []string{"evt.relay.0", "evt.relay.1", "evt.relay.2"}, published)
	for i, e := range events {
		want := "PENDING"
		if i < 3 {
			want = "PUBLISHED"
		}
		assert.Equal(t, want, statusOf(t, e.ID), "event %d", i)
	}
}

// Shutdown during a batch stops it before the next event; what was already published is still
// recorded, the rest stays PENDING.
func TestOutboxRepository_Relay_ShutdownStopsBatchAndKeepsPublished(t *testing.T) {
	repo := NewOutboxRepository(sharedDB)
	events := seedOutbox(t, 3)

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
	assert.Equal(t, "PUBLISHED", statusOf(t, events[0].ID))
	assert.Equal(t, "PENDING", statusOf(t, events[1].ID))
	assert.Equal(t, "PENDING", statusOf(t, events[2].ID))
}

// funcPublisher is a rabbitmq.Publisher whose Publish runs fn.
type funcPublisher struct {
	MockPublisher
	fn func() error
}

func (p *funcPublisher) Publish(context.Context, string, string, any) error { return p.fn() }

// A failing claim query aborts the batch with its error and publishes nothing.
func TestOutboxRepository_Relay_ClaimErrorIsReturned(t *testing.T) {
	db := failingDB(t, "query", "outbox_events")

	err := NewOutboxRepository(db).Relay(context.Background(), 10, func(context.Context, domain.OutboxEvent) error {
		t.Fatal("nothing may be published without a claimed batch")
		return nil
	})

	assert.Error(t, err)
}
