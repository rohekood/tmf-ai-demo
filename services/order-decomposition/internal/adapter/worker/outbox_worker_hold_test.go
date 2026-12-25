package worker_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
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

// seedTopic inserts n PENDING rows of topic created about age ago (the table is left as it is);
// it returns their ids oldest first.
func seedTopic(t *testing.T, db *gorm.DB, topic string, n int, age time.Duration) []string {
	t.Helper()
	ids := make([]string, n)
	for i := range ids {
		ids[i] = uuid.NewString()
		require.NoError(t, db.Create(&repository.OutboxTable{
			ID: ids[i], Topic: topic, Payload: []byte(`{}`), Status: "PENDING",
			CreatedAt: time.Now().UTC().Add(-age + time.Duration(i)*time.Millisecond),
		}).Error)
	}
	return ids
}

func nextAttemptInFuture(t *testing.T, db *gorm.DB, id string) bool {
	t.Helper()
	var future bool
	require.NoError(t, db.Raw("SELECT next_attempt_at > now() FROM outbox_events WHERE id = ?", id).Scan(&future).Error)
	return future
}

// More unroutable rows than one batch must not starve a routable row behind them: the held rows
// back off, so the next poll claims the rest of them and the routable row.
func TestOutboxWorker_HeldRowsDoNotStarveOthers(t *testing.T) {
	db := setupDB(t)
	require.NoError(t, db.Exec("DELETE FROM outbox_events").Error)
	held := seedTopic(t, db, "held", 12, time.Hour)
	ok := seedTopic(t, db, "ok", 1, time.Minute)[0]

	pub := new(MockPublisher)
	pub.On("Publish", mock.Anything, "ex", "held", mock.Anything).Return(fmt.Errorf("x: %w", rabbitmq.ErrUnroutable))
	pub.On("Publish", mock.Anything, "ex", "ok", mock.Anything).Return(nil)
	w := worker.NewOutboxWorker(db, pub, "ex")

	w.ProcessEvents(context.Background()) // claims ten held rows only
	assert.Equal(t, "PENDING", statusOf(t, db, ok))
	pub.AssertNumberOfCalls(t, "Publish", 10)
	for _, id := range held[:10] {
		assert.True(t, nextAttemptInFuture(t, db, id), "a held row is backed off")
	}
	assert.False(t, nextAttemptInFuture(t, db, held[10]), "an unclaimed row stays due")

	w.ProcessEvents(context.Background()) // the last two held rows and the routable one
	assert.Equal(t, "PUBLISHED", statusOf(t, db, ok), "the routable row is not starved")
	pub.AssertNumberOfCalls(t, "Publish", 13)
	for _, id := range held {
		assert.Equal(t, "PENDING", statusOf(t, db, id))
	}

	w.ProcessEvents(context.Background()) // everything left is backed off
	pub.AssertNumberOfCalls(t, "Publish", 13)

	// Once the backoff passes, the held rows are retried (and delivered when routable again).
	require.NoError(t, db.Exec("UPDATE outbox_events SET next_attempt_at = now() WHERE status = 'PENDING'").Error)
	pub2 := new(MockPublisher)
	pub2.On("Publish", mock.Anything, "ex", "held", mock.Anything).Return(nil)
	worker.NewOutboxWorker(db, pub2, "ex").ProcessEvents(context.Background())
	for _, id := range held[:10] {
		assert.Equal(t, "PUBLISHED", statusOf(t, db, id))
	}
}

// A failed publish (not only an unroutable one) backs the row off too.
func TestOutboxWorker_FailedPublishBacksOff(t *testing.T) {
	db := setupDB(t)
	require.NoError(t, db.Exec("DELETE FROM outbox_events").Error)
	id := seedTopic(t, db, "t", 1, time.Minute)[0]
	pub := new(MockPublisher)
	pub.On("Publish", mock.Anything, "ex", "t", mock.Anything).Return(errors.New("broker down"))

	w := worker.NewOutboxWorker(db, pub, "ex")
	w.ProcessEvents(context.Background())
	w.ProcessEvents(context.Background())

	pub.AssertNumberOfCalls(t, "Publish", 1)
	assert.True(t, nextAttemptInFuture(t, db, id))
	assert.Equal(t, "PENDING", statusOf(t, db, id))
}

// The warning is logged when a routing key is first held and then once per minute with the
// distinct rows held and the oldest age, not once per row per poll.
func TestOutboxWorker_HeldWarningIsRateLimited(t *testing.T) {
	db := setupDB(t)
	require.NoError(t, db.Exec("DELETE FROM outbox_events").Error)
	seedTopic(t, db, "held", 3, time.Hour)
	logs := captureLogs(t)
	pub := new(MockPublisher)
	pub.On("Publish", mock.Anything, "ex", "held", mock.Anything).Return(fmt.Errorf("x: %w", rabbitmq.ErrUnroutable))
	clock := time.Now()
	w := worker.NewOutboxWorker(db, pub, "ex")
	w.SetClock(func() time.Time { return clock })
	due := func() { require.NoError(t, db.Exec("UPDATE outbox_events SET next_attempt_at = now()").Error) }
	count := func() int { return strings.Count(logs.String(), "No queue bound") }

	w.ProcessEvents(context.Background())
	assert.Equal(t, 1, count(), "logged once when first held, not once per row")
	assert.Contains(t, logs.String(), "held_rows=1")
	for range 5 {
		clock = clock.Add(10 * time.Second) // retries keep the stream alive
		due()
		w.ProcessEvents(context.Background())
	}
	assert.Equal(t, 1, count(), "retries inside the minute stay quiet")

	clock = clock.Add(11 * time.Second)
	due()
	w.ProcessEvents(context.Background())
	assert.Equal(t, 2, count())
	assert.Contains(t, logs.String(), "held_rows=3")
	assert.Contains(t, logs.String(), "oldest_held_age=1h")
}

// A broker outage fails every due row each poll; the generic failure is logged when first seen
// and then once a minute per routing key with the number of rows, not once per row per poll.
func TestOutboxWorker_PublishFailureIsRateLimited(t *testing.T) {
	db := setupDB(t)
	require.NoError(t, db.Exec("DELETE FROM outbox_events").Error)
	seedTopic(t, db, "down", 3, time.Hour)
	logs := captureLogs(t)
	pub := new(MockPublisher)
	pub.On("Publish", mock.Anything, "ex", "down", mock.Anything).Return(errors.New("broker down"))
	clock := time.Now()
	w := worker.NewOutboxWorker(db, pub, "ex")
	w.SetClock(func() time.Time { return clock })
	due := func() { require.NoError(t, db.Exec("UPDATE outbox_events SET next_attempt_at = now()").Error) }
	count := func() int { return strings.Count(logs.String(), "Failed to publish event") }

	w.ProcessEvents(context.Background())
	assert.Equal(t, 1, count(), "one error for the first failure, not one per row")
	assert.Contains(t, logs.String(), "failed_rows=1")
	for range 5 {
		clock = clock.Add(10 * time.Second) // retries keep the stream alive
		due()
		w.ProcessEvents(context.Background())
	}
	assert.Equal(t, 1, count(), "retries inside the minute stay quiet")

	clock = clock.Add(11 * time.Second)
	due()
	w.ProcessEvents(context.Background())
	assert.Equal(t, 2, count())
	assert.Contains(t, logs.String(), "failed_rows=3")
	assert.Contains(t, logs.String(), "class=error")
	assert.Contains(t, logs.String(), "oldest_failed_age=1h")
}

// If recording the backoff fails the transaction rolls back and the error is logged.
func TestOutboxWorker_BackoffUpdateFailure(t *testing.T) {
	for name, pubErr := range map[string]error{
		"unroutable":   fmt.Errorf("x: %w", rabbitmq.ErrUnroutable),
		"publish fail": errors.New("broker down"),
	} {
		t.Run(name, func(t *testing.T) {
			db := setupDB(t)
			require.NoError(t, db.Exec("DELETE FROM outbox_events").Error)
			id := seedTopic(t, db, "t", 1, time.Minute)[0]
			errInjected := errors.New("injected backoff failure")
			require.NoError(t, db.Callback().Update().Before("gorm:update").Register("fail:update",
				func(tx *gorm.DB) { _ = tx.AddError(errInjected) }))
			logs := captureLogs(t)
			pub := new(MockPublisher)
			pub.On("Publish", mock.Anything, "ex", "t", mock.Anything).Return(pubErr)

			worker.NewOutboxWorker(db, pub, "ex").ProcessEvents(context.Background())

			assert.Contains(t, logs.String(), "Outbox worker error")
			assert.Contains(t, logs.String(), errInjected.Error())
			assert.Equal(t, "PENDING", statusOf(t, setupDB(t), id))
		})
	}
}
