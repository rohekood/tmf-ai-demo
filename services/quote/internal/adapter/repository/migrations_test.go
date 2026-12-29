package repository_test

import (
	"net/url"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func openGorm(t *testing.T, url string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(gormPostgres.Open(url), &gorm.Config{})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

// freshDBURL creates an empty database next to the shared test one, so a migration test can walk
// the version up and down without disturbing the other tests' schema.
func freshDBURL(t *testing.T, name string) string {
	t.Helper()
	base := strings.TrimSpace(dbURL)
	admin := openGorm(t, base)
	require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
	// Registered before the caller's own cleanups, so it runs after they have closed their
	// migrate instance and connections (t.Cleanup is LIFO); FORCE covers any straggler.
	t.Cleanup(func() { _ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)").Error })

	u, err := url.Parse(base)
	require.NoError(t, err)
	u.Path = "/" + name
	return u.String()
}

// TestMigration000004_DownThenUpRoundTrip: the published-outbox index is dropped by the down
// migration, recreated by the up migration, and nothing else changes on the way.
func TestMigration000004_DownThenUpRoundTrip(t *testing.T) {
	url := freshDBURL(t, "migration_roundtrip")
	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })

	db := openGorm(t, url)
	indexDef := func() string {
		var def string
		require.NoError(t, db.Raw(`SELECT indexdef FROM pg_indexes WHERE indexname = 'idx_outbox_published'`).Scan(&def).Error)
		return def
	}
	version := func() uint {
		v, dirty, err := m.Version()
		require.NoError(t, err)
		require.False(t, dirty)
		return v
	}

	require.NoError(t, m.Migrate(4))
	require.EqualValues(t, 4, version())
	want := indexDef()
	assert.Contains(t, want, "(created_at)")

	require.NoError(t, m.Steps(-1), "000004 down")
	assert.EqualValues(t, 3, version())
	assert.Empty(t, indexDef(), "the down migration drops the index")

	require.NoError(t, m.Steps(1), "000004 up again")
	assert.EqualValues(t, 4, version())
	assert.Equal(t, want, indexDef(), "the up migration recreates the same index")
}

// TestMigration000005_DownThenUpRoundTrip: the one-time fee column is added to both tables by the
// up migration and dropped by the down migration.
func TestMigration000005_DownThenUpRoundTrip(t *testing.T) {
	url := freshDBURL(t, "migration_roundtrip_5")
	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })

	db := openGorm(t, url)
	columns := func() int {
		var n int
		require.NoError(t, db.Raw(`SELECT count(*) FROM information_schema.columns
			WHERE column_name = 'one_time' AND table_name IN ('priced_carts', 'quotes')`).Scan(&n).Error)
		return n
	}

	require.NoError(t, m.Up())
	assert.Equal(t, 2, columns())
	require.NoError(t, m.Steps(-3), "000007, 000006 and 000005 down")
	assert.Equal(t, 0, columns())
	require.NoError(t, m.Steps(3), "000005, 000006 and 000007 up again")
	assert.Equal(t, 2, columns())
}
