package repository_test

import (
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Migration 000007 adds the partial index the outbox pruner uses to find PUBLISHED rows by age;
// its down drops it and the up creates it again. It runs in a database of its own so the other
// tests' schema is never rolled back under them.
func TestMigration000007_OutboxPublishedIndexUpAndDown(t *testing.T) {
	base := os.Getenv("DB_URL")
	require.NotEmpty(t, base)
	adminDB, err := gorm.Open(gormPostgres.Open(base), &gorm.Config{})
	require.NoError(t, err)
	dbName := "mig7_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	require.NoError(t, adminDB.Exec("CREATE DATABASE "+dbName).Error)
	t.Cleanup(func() {
		if sqlDB, err := adminDB.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	t.Cleanup(func() { require.NoError(t, adminDB.Exec("DROP DATABASE "+dbName+" WITH (FORCE)").Error) })

	u, err := url.Parse(base)
	require.NoError(t, err)
	u.Path = "/" + dbName
	dbURL := u.String()

	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", dbURL)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	indexDef := func() string {
		var def string
		require.NoError(t, db.Raw(`SELECT COALESCE(max(indexdef), '') FROM pg_indexes
			WHERE tablename = 'outbox_events' AND indexname = 'idx_outbox_published'`).Scan(&def).Error)
		return def
	}

	require.NoError(t, m.Migrate(6))
	assert.Empty(t, indexDef(), "the index does not exist before 000007")

	require.NoError(t, m.Steps(1))
	up := indexDef()
	assert.Contains(t, up, "(created_at)")
	assert.Contains(t, up, "WHERE")
	assert.Contains(t, up, "'PUBLISHED'")

	require.NoError(t, m.Steps(-1))
	assert.Empty(t, indexDef(), "the down migration drops the index")

	require.NoError(t, m.Steps(1))
	assert.Equal(t, up, indexDef(), "the up migration recreates the same index")
}
