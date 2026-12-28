package postgres_test

import (
	"context"
	"testing"
	"time"

	"tmf/services/qualification/internal/core/domain"
	"tmf/services/qualification/internal/infrastructure/postgres"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPruneOutbox_RemovesOnlyPublishedRowsOlderThanTheCutoff(t *testing.T) {
	db, _ := startPG(t)
	ctx := context.Background()
	outbox := postgres.NewOutboxRepository(db)
	ancient := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	seed := func(status string, at time.Time) string {
		e := newEvent("evt.qual.checked")
		require.NoError(t, runTx(db, ctx, func(ctx context.Context) error { return outbox.Add(ctx, e) }))
		_, err := db.Exec(`UPDATE outbox_events SET status = $1, created_at = $2 WHERE id = $3`, status, at, e.ID)
		require.NoError(t, err)
		return e.ID
	}
	oldPublished := seed(domain.OutboxStatusPublished, ancient)
	oldPending := seed(domain.OutboxStatusPending, ancient)
	oldInFlight := seed(domain.OutboxStatusInFlight, ancient)
	freshPublished := seed(domain.OutboxStatusPublished, time.Now())

	removed, err := postgres.NewOutboxWorker(db, nil, "ex", quietLogger()).PruneOutbox(ctx, time.Now().Add(-time.Hour))

	require.NoError(t, err)
	assert.EqualValues(t, 1, removed)
	assert.Zero(t, count(t, db, `SELECT count(*) FROM outbox_events WHERE id = $1`, oldPublished))
	for _, id := range []string{oldPending, oldInFlight, freshPublished} {
		assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM outbox_events WHERE id = $1`, id))
	}
}

func TestPruneOutbox_ReportsAFailure(t *testing.T) {
	db, _ := startPG(t)
	w := postgres.NewOutboxWorker(db, nil, "ex", quietLogger())
	require.NoError(t, db.Close())

	removed, err := w.PruneOutbox(context.Background(), time.Now())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "prune published outbox rows")
	assert.Zero(t, removed)
}
