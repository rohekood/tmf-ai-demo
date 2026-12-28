package worker_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/adapter/worker"
)

func TestPruneOutbox_RemovesOnlyPublishedRowsOlderThanTheCutoff(t *testing.T) {
	cleanOutbox(t)
	ancient := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	add := func(status repository.OutboxEventStatus, at time.Time) string {
		e := &repository.OutboxEventModel{RoutingKey: "x", Payload: []byte(`{}`), Status: status, CreatedAt: at}
		require.NoError(t, sharedDB.Create(e).Error)
		return e.ID
	}
	oldPublished := add(repository.StatusPublished, ancient)
	oldPending := add(repository.StatusPending, ancient)
	oldFailed := add(repository.StatusFailed, ancient)
	oldDead := add(repository.StatusDead, ancient)
	freshPublished := add(repository.StatusPublished, time.Now())
	w := worker.NewOutboxWorker(sharedDB, nil)

	removed, err := w.PruneOutbox(context.Background(), time.Now().Add(-time.Hour))

	require.NoError(t, err)
	assert.EqualValues(t, 1, removed)
	var left []string
	require.NoError(t, sharedDB.Model(&repository.OutboxEventModel{}).Pluck("id", &left).Error)
	assert.ElementsMatch(t, []string{oldPending, oldFailed, oldDead, freshPublished}, left)
	assert.NotContains(t, left, oldPublished)
}

func TestPruneOutbox_ReportsAFailure(t *testing.T) {
	cleanOutbox(t)
	boom := errors.New("boom")
	// A handle of its own, so the callback does not leak into the shared one.
	db := sharedDB.Session(&gorm.Session{NewDB: true})
	require.NoError(t, db.Callback().Delete().Before("gorm:delete").Register("fail-delete", func(tx *gorm.DB) { _ = tx.AddError(boom) }))
	t.Cleanup(func() { require.NoError(t, db.Callback().Delete().Remove("fail-delete")) })

	removed, err := worker.NewOutboxWorker(db, nil).PruneOutbox(context.Background(), time.Now())

	assert.ErrorIs(t, err, boom)
	assert.Zero(t, removed)
}
