package worker_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/shopping-cart/internal/adapter/repository"
	"tmf/services/shopping-cart/internal/adapter/worker"
	"tmf/services/shopping-cart/internal/core/domain"
)

func TestPruneOutbox_RemovesOnlyPublishedRowsOlderThanTheCutoff(t *testing.T) {
	db := setupDB(t)
	ancient := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	add := func(status string, at time.Time) string {
		id := uuid.NewString()
		require.NoError(t, db.Create(&repository.OutboxTable{ID: id, Topic: "x", Payload: []byte(`{}`), Status: status, CreatedAt: at}).Error)
		t.Cleanup(func() { db.Delete(&repository.OutboxTable{}, "id = ?", id) })
		return id
	}
	oldPublished := add(domain.OutboxStatusPublished, ancient)
	oldPending := add(domain.OutboxStatusPending, ancient)
	freshPublished := add(domain.OutboxStatusPublished, time.Now())
	w := worker.NewOutboxWorker(db, nil, "ex.test")

	removed, err := w.PruneOutbox(context.Background(), time.Now().Add(-time.Hour))

	require.NoError(t, err)
	// The shared database may hold other tests' published rows from before the cutoff, so the
	// count is checked against what this test seeded.
	assert.GreaterOrEqual(t, removed, int64(1))
	var left []string
	require.NoError(t, db.Model(&repository.OutboxTable{}).Where("id IN ?", []string{oldPublished, oldPending, freshPublished}).Pluck("id", &left).Error)
	assert.ElementsMatch(t, []string{oldPending, freshPublished}, left)
}

func TestPruneOutbox_ReportsAFailure(t *testing.T) {
	boom := errors.New("boom")
	// A handle of its own, so the callback does not leak into the shared tests' handles.
	db := setupDB(t)
	require.NoError(t, db.Callback().Delete().Before("gorm:delete").Register("fail-delete", func(tx *gorm.DB) { _ = tx.AddError(boom) }))

	removed, err := worker.NewOutboxWorker(db, nil, "ex.test").PruneOutbox(context.Background(), time.Now())

	assert.ErrorIs(t, err, boom)
	assert.Zero(t, removed)
}
