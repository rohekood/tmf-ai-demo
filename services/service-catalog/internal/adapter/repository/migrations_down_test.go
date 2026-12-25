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

// Migration 000006 down undoes only what its up added: the seeded router link, and the RFS_CPE
// specification only while it is still as seeded and has no other link.
func TestMigration000006Down_KeepsWhatTheUpDidNotAdd(t *testing.T) {
	const links = `SELECT count(*) FROM service_specification_offerings WHERE spec_id = 'RFS_CPE'`
	const specs = `SELECT count(*) FROM service_specifications WHERE id = 'RFS_CPE'`

	t.Run("an untouched seed is removed and comes back on the next up", func(t *testing.T) {
		url := newDatabaseURL(t)
		require.NoError(t, repository.Migrate(url))
		db := openDB(t, url)
		require.NoError(t, repository.Steps(url, -1))
		assert.Zero(t, count(t, db, specs))
		assert.Zero(t, count(t, db, links))
		assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM service_specification_offerings`), "the Fiber links stay")
		require.NoError(t, repository.Migrate(url))
		assert.Equal(t, 1, count(t, db, specs))
		assert.Equal(t, 1, count(t, db, links))
	})

	t.Run("a link added after the seed survives and keeps the specification", func(t *testing.T) {
		url := newDatabaseURL(t)
		require.NoError(t, repository.Migrate(url))
		db := openDB(t, url)
		require.NoError(t, db.Exec(`INSERT INTO service_specification_offerings (offering_id, spec_id, position)
			VALUES ('PO_ADMIN_ADDED', 'RFS_CPE', 1)`).Error)
		require.NoError(t, repository.Steps(url, -1))
		assert.Equal(t, 1, count(t, db, specs))
		assert.Equal(t, 1, count(t, db, links), "only the seeded PO_WIFI6_ROUTER link is gone")
		assert.Equal(t, 1, count(t, db, links+` AND offering_id = 'PO_ADMIN_ADDED'`))
		require.NoError(t, repository.Migrate(url))
		assert.Equal(t, 2, count(t, db, links), "the up puts the seeded link back")
	})

	t.Run("a specification modified after the seed is kept", func(t *testing.T) {
		url := newDatabaseURL(t)
		require.NoError(t, repository.Migrate(url))
		db := openDB(t, url)
		require.NoError(t, db.Exec(`UPDATE service_specifications SET description = 'edited' WHERE id = 'RFS_CPE'`).Error)
		require.NoError(t, repository.Steps(url, -1))
		assert.Equal(t, 1, count(t, db, specs))
		assert.Zero(t, count(t, db, links))
		require.NoError(t, repository.Migrate(url))
		assert.Equal(t, 1, count(t, db, specs), "the up is idempotent")
		assert.Equal(t, 1, count(t, db, specs+` AND description = 'edited'`), "the kept row is not overwritten")
		assert.Equal(t, 1, count(t, db, links+` AND offering_id = 'PO_WIFI6_ROUTER'`), "the seeded link comes back")
	})

	t.Run("a specification another one depends on is kept", func(t *testing.T) {
		url := newDatabaseURL(t)
		require.NoError(t, repository.Migrate(url))
		db := openDB(t, url)
		require.NoError(t, db.Exec(`INSERT INTO service_specification_relationships (source_id, position, target_id, relationship_type)
			VALUES ('CFS_HSI', 1, 'RFS_CPE', 'dependency')`).Error)
		require.NoError(t, repository.Steps(url, -1))
		assert.Equal(t, 1, count(t, db, specs))
		require.NoError(t, repository.Migrate(url))
		assert.Equal(t, 1, count(t, db, specs), "the up is idempotent")
		assert.Equal(t, 1, count(t, db, links+` AND offering_id = 'PO_WIFI6_ROUTER'`), "the seeded link comes back")
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM service_specification_relationships WHERE target_id = 'RFS_CPE'`))
	})
}
