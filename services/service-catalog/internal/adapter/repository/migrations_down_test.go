package repository_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/service-catalog/internal/adapter/repository"
)

func count(t *testing.T, db *gorm.DB, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, db.Raw(query, args...).Scan(&n).Error)
	return n
}

// Migration 000007 adds the partial index the outbox pruner uses to find PUBLISHED rows by age;
// its down drops it and the next up creates it again.
func TestMigration000007_OutboxPublishedIndexUpAndDown(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	db := openDB(t, url)
	indexDef := func() string {
		var def string
		require.NoError(t, db.Raw(`SELECT COALESCE(max(indexdef), '') FROM pg_indexes
			WHERE tablename = 'outbox_events' AND indexname = 'idx_outbox_published'`).Scan(&def).Error)
		return def
	}

	up := indexDef()
	assert.Contains(t, up, "(created_at)")
	assert.Contains(t, up, "WHERE")
	assert.Contains(t, up, "'PUBLISHED'")

	require.NoError(t, repository.Steps(url, -1))
	assert.Empty(t, indexDef(), "the down migration drops the index")

	require.NoError(t, repository.Migrate(url))
	assert.Equal(t, up, indexDef(), "the up migration recreates the same index")
}
