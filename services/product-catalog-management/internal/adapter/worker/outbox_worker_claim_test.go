package worker_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"tmf/services/product-catalog-management/internal/adapter/publisher"
	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/adapter/worker"
)

// Two replicas polling at the same time must not publish the same event twice: rows a replica is
// publishing are claimed (FOR UPDATE SKIP LOCKED) and skipped by the other.
func TestOutboxWorker_ProcessBatch_ConcurrentReplicasDoNotDoublePublish(t *testing.T) {
	cleanOutbox(t)
	mockPubA, mockPubB := new(MockRabbitMQPublisher), new(MockRabbitMQPublisher)
	wA := worker.NewOutboxWorker(sharedDB, publisher.NewRabbitMQPublisher(mockPubA, "ex"))
	wB := worker.NewOutboxWorker(sharedDB, publisher.NewRabbitMQPublisher(mockPubB, "ex"))
	event := &repository.OutboxEventModel{RoutingKey: "evt.claim", Payload: json.RawMessage(`{}`), Status: repository.StatusPending}
	require.NoError(t, sharedDB.Create(event).Error)

	inPublish := make(chan struct{})
	release := make(chan struct{})
	mockPubA.On("Publish", mock.Anything, "ex", "evt.claim", mock.Anything).
		Run(func(mock.Arguments) { close(inPublish); <-release }).Return(nil).Once()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); wA.ProcessBatch(context.Background()) }()
	<-inPublish

	// Replica B polls while A is mid-publish: the row is claimed, so B sees nothing.
	wB.ProcessBatch(context.Background())
	mockPubB.AssertNotCalled(t, "Publish", mock.Anything, mock.Anything, mock.Anything, mock.Anything)

	close(release)
	wg.Wait()
	assert.Equal(t, repository.StatusPublished, loadEvent(t, event.ID).Status)
	mockPubA.AssertNumberOfCalls(t, "Publish", 1)
}

// The claim is released with the batch: a failed save rolls everything back, the event stays
// PENDING and a later poll (or replica) can pick it up.
func TestOutboxWorker_ProcessBatch_ClaimIsReleasedWhenBatchEnds(t *testing.T) {
	cleanOutbox(t)
	mockPub := new(MockRabbitMQPublisher)
	w := worker.NewOutboxWorker(sharedDB, publisher.NewRabbitMQPublisher(mockPub, "ex"))
	event := &repository.OutboxEventModel{RoutingKey: "evt.rel", Payload: json.RawMessage(`{}`), Status: repository.StatusPending}
	require.NoError(t, sharedDB.Create(event).Error)
	mockPub.On("Publish", mock.Anything, "ex", "evt.rel", mock.Anything).Return(assert.AnError).Once()

	w.ProcessBatch(context.Background())

	var locked int64
	require.NoError(t, sharedDB.Raw("SELECT count(*) FROM pg_locks l JOIN pg_class c ON c.oid = l.relation WHERE c.relname = 'outbox_events' AND l.mode = 'RowShareLock'").Scan(&locked).Error)
	assert.Zero(t, locked, "no transaction may stay open after the batch")
}

// DEAD events are surfaced periodically as a structured error-level log with the count.
func TestOutboxWorker_ReportDead_LogsCountAtErrorLevel(t *testing.T) {
	cleanOutbox(t)
	logs := captureLog(t)
	w := worker.NewOutboxWorker(sharedDB, publisher.NewRabbitMQPublisher(new(MockRabbitMQPublisher), "ex"))

	w.ReportDead(context.Background())
	assert.NotContains(t, logs.String(), "dead", "nothing is logged while no event is DEAD")

	for i := 0; i < 2; i++ {
		require.NoError(t, sharedDB.Create(&repository.OutboxEventModel{RoutingKey: "evt.dead", Payload: json.RawMessage(`{}`), Status: repository.StatusDead}).Error)
	}
	w.ReportDead(context.Background())

	out := logs.String()
	assert.Contains(t, out, "ERROR")
	assert.Contains(t, out, "outbox has DEAD events")
	assert.Contains(t, out, "dead_count=2")
}

func TestOutboxWorker_ReportDead_QueryErrorIsLogged(t *testing.T) {
	cleanOutbox(t)
	logs := captureLog(t)
	w := worker.NewOutboxWorker(sharedDB, publisher.NewRabbitMQPublisher(new(MockRabbitMQPublisher), "ex"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	w.ReportDead(ctx)

	assert.Contains(t, logs.String(), "Error counting DEAD outbox events")
}

// Start reports DEAD events right away and then on every report interval.
func TestOutboxWorker_Start_ReportsDeadEventsPeriodically(t *testing.T) {
	cleanOutbox(t)
	logs := captureLog(t)
	w := worker.NewOutboxWorker(sharedDB, publisher.NewRabbitMQPublisher(new(MockRabbitMQPublisher), "ex"))
	w.SetDeadReportInterval(20 * time.Millisecond)
	require.NoError(t, sharedDB.Create(&repository.OutboxEventModel{RoutingKey: "evt.dead", Payload: json.RawMessage(`{}`), Status: repository.StatusDead}).Error)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.Start(ctx) }()
	require.Eventually(t, func() bool {
		return strings.Count(logs.String(), "dead_count=1") >= 3
	}, 5*time.Second, 10*time.Millisecond)
	cancel()
	<-done
}
