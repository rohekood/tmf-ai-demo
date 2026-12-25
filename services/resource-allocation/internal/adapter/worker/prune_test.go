package worker_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/resource-allocation/internal/adapter/repository"
)

func TestPruneOutbox_RemovesOnlyPublishedRowsOlderThanTheCutoff(t *testing.T) {
	w, _, db := newWorker(t)
	ancient := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	mk := func(status repository.OutboxEventStatus, at time.Time) string {
		e := add(t, db, "evt.x", status, "")
		require.NoError(t, db.Model(e).Update("created_at", at).Error)
		return e.ID
	}
	oldPublished := mk(repository.StatusPublished, ancient)
	oldPending := mk(repository.StatusPending, ancient)
	oldFailed := mk(repository.StatusFailed, ancient)
	oldDead := mk(repository.StatusDead, ancient)
	freshPublished := mk(repository.StatusPublished, time.Now())

	removed, err := w.PruneOutbox(context.Background(), time.Now().Add(-time.Hour))

	require.NoError(t, err)
	assert.EqualValues(t, 1, removed)
	var left []string
	require.NoError(t, db.Model(&repository.OutboxEventModel{}).Pluck("id", &left).Error)
	assert.ElementsMatch(t, []string{oldPending, oldFailed, oldDead, freshPublished}, left)
	assert.NotContains(t, left, oldPublished)
}

func TestPruneOutbox_ReportsAFailure(t *testing.T) {
	w, _, db := newWorker(t)
	boom := errors.New("boom")
	require.NoError(t, db.Callback().Delete().Before("gorm:delete").Register("fail-delete", func(tx *gorm.DB) { _ = tx.AddError(boom) }))

	removed, err := w.PruneOutbox(context.Background(), time.Now())

	assert.ErrorIs(t, err, boom)
	assert.Zero(t, removed)
}
