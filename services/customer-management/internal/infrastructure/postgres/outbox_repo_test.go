package postgres

import (
	"context"
	"testing"
	"time"
	"tmf/services/customer-management/internal/domain"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOutboxRepository_FetchAndMark(t *testing.T) {
	if sharedDB == nil {
		t.Fatal("Shared DB not initialized")
	}
	sharedDB.Exec("TRUNCATE TABLE outbox_events")

	repo := NewOutboxRepository(sharedDB)
	ctx := context.Background()

	// Seed events
	event1 := &domain.OutboxEvent{
		ID:         uuid.New().String(),
		RoutingKey: "test.1",
		Payload:    []byte("{}"),
		Status:     "PENDING",
		CreatedAt:  time.Now().Add(-1 * time.Minute),
	}
	event2 := &domain.OutboxEvent{
		ID:         uuid.New().String(),
		RoutingKey: "test.2",
		Payload:    []byte("{}"),
		Status:     "PUBLISHED", // Should not be fetched
		CreatedAt:  time.Now(),
	}

	require.NoError(t, repo.Save(asTx(ctx, repo.db), event1))
	require.NoError(t, repo.Save(asTx(ctx, repo.db), event2))

	// Test FetchPending
	fetched, err := repo.FetchPending(ctx, 10)
	require.NoError(t, err)
	require.Len(t, fetched, 1)
	assert.Equal(t, event1.ID, fetched[0].ID)

	// Test MarkAsProcessed
	err = repo.MarkAsProcessed(ctx, event1.ID)
	require.NoError(t, err)

	// Verify status updated
	var updated outboxEventModel
	err = sharedDB.First(&updated, "id = ?", event1.ID).Error
	require.NoError(t, err)
	assert.Equal(t, "PUBLISHED", updated.Status)
	assert.NotNil(t, updated.ProcessedAt)

	// Verify FetchPending returns nothing now
	fetchedAgain, err := repo.FetchPending(ctx, 10)
	require.NoError(t, err)
	require.Len(t, fetchedAgain, 0)
}

func TestOutboxRepository_PruneOutbox_RemovesOnlyPublishedRowsOlderThanTheCutoff(t *testing.T) {
	require.NoError(t, sharedDB.Exec("TRUNCATE TABLE outbox_events").Error)
	repo := NewOutboxRepository(sharedDB)
	ctx := context.Background()
	ancient := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	seed := func(status string, at time.Time) string {
		e := &domain.OutboxEvent{ID: uuid.New().String(), RoutingKey: "x", Payload: []byte("{}"), Status: status, CreatedAt: at}
		require.NoError(t, repo.Save(asTx(ctx, repo.db), e))
		return e.ID
	}
	oldPublished := seed("PUBLISHED", ancient)
	oldPending := seed("PENDING", ancient)
	oldFailed := seed("FAILED", ancient)
	freshPublished := seed("PUBLISHED", time.Now())

	removed, err := repo.PruneOutbox(ctx, time.Now().Add(-time.Hour))

	require.NoError(t, err)
	assert.EqualValues(t, 1, removed)
	var left []string
	require.NoError(t, sharedDB.Model(&outboxEventModel{}).Pluck("id", &left).Error)
	assert.ElementsMatch(t, []string{oldPending, oldFailed, freshPublished}, left)
	assert.NotContains(t, left, oldPublished)
}

func TestOutboxRepository_PruneOutbox_ReportsAFailure(t *testing.T) {
	removed, err := NewOutboxRepository(failingDB(t, "delete", "outbox_events")).PruneOutbox(context.Background(), time.Now())

	assert.ErrorIs(t, err, errInjected)
	assert.Zero(t, removed)
}
