package repository_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"strings"

	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// 000006 adds the outbox retry columns on top of existing rows, and its down
// migration removes them again, folding DEAD events back into FAILED.
func TestMigration000006_OutboxRetryUpAndDown(t *testing.T) {
	ctx := context.Background()
	require.NoError(t, sharedDB.Exec("CREATE DATABASE outboxretrymig").Error)
	t.Cleanup(func() { _ = sharedDB.Exec("DROP DATABASE IF EXISTS outboxretrymig WITH (FORCE)").Error })
	base, err := pgContainer.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	url := strings.Replace(base, "/testdb", "/outboxretrymig", 1)

	dir, err := filepath.Abs("migrations")
	require.NoError(t, err)
	_, err = os.Stat(dir)
	require.NoError(t, err)
	m, err := migrate.New("file://"+dir, url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })

	require.NoError(t, m.Migrate(5))
	db := openMigDB(t, url)
	require.NoError(t, db.Exec(`INSERT INTO outbox_events (id, routing_key, payload, status)
		VALUES (gen_random_uuid(), 'k', '{}', 'FAILED')`).Error)
	assert.Zero(t, columnCount(t, db), "retry columns must not exist before 000006")

	require.NoError(t, m.Steps(1))
	assert.Equal(t, 2, columnCount(t, db))
	var row struct {
		Attempts      int
		NextAttemptAt *string
	}
	require.NoError(t, db.Raw("SELECT attempts, next_attempt_at::text AS next_attempt_at FROM outbox_events").Scan(&row).Error)
	assert.Zero(t, row.Attempts, "existing rows default to 0 attempts")
	assert.Nil(t, row.NextAttemptAt, "existing rows are due immediately")

	require.NoError(t, db.Exec("UPDATE outbox_events SET status = 'DEAD', attempts = 8").Error)
	require.NoError(t, m.Steps(-1))
	assert.Zero(t, columnCount(t, db))
	var status string
	require.NoError(t, db.Raw("SELECT status FROM outbox_events").Scan(&status).Error)
	assert.Equal(t, "FAILED", status)
}

func columnCount(t *testing.T, db *gorm.DB) int {
	t.Helper()
	var n int
	require.NoError(t, db.Raw(`SELECT count(*) FROM information_schema.columns
		WHERE table_name = 'outbox_events' AND column_name IN ('attempts', 'next_attempt_at')`).Scan(&n).Error)
	return n
}

func openMigDB(t *testing.T, url string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(gormPostgres.Open(url), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

// 000007 indexes the retry poll: a partial index on next_attempt_at for FAILED rows only.
func TestMigration000007_FailedRetryIndexUpAndDown(t *testing.T) {
	ctx := context.Background()
	require.NoError(t, sharedDB.Exec("CREATE DATABASE outboxidxmig").Error)
	t.Cleanup(func() { _ = sharedDB.Exec("DROP DATABASE IF EXISTS outboxidxmig WITH (FORCE)").Error })
	base, err := pgContainer.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	url := strings.Replace(base, "/testdb", "/outboxidxmig", 1)

	dir, err := filepath.Abs("migrations")
	require.NoError(t, err)
	m, err := migrate.New("file://"+dir, url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })

	require.NoError(t, m.Migrate(6))
	db := openMigDB(t, url)
	assert.Empty(t, failedRetryIndexDef(t, db), "index must not exist before 000007")

	require.NoError(t, m.Steps(1))
	def := failedRetryIndexDef(t, db)
	assert.Contains(t, def, "(next_attempt_at)")
	assert.Contains(t, def, "status")
	assert.Contains(t, def, "'FAILED'")

	require.NoError(t, m.Steps(-1))
	assert.Empty(t, failedRetryIndexDef(t, db))
}

func failedRetryIndexDef(t *testing.T, db *gorm.DB) string {
	t.Helper()
	var def string
	require.NoError(t, db.Raw(`SELECT COALESCE(max(indexdef), '') FROM pg_indexes
		WHERE tablename = 'outbox_events' AND indexname = 'idx_outbox_events_failed_next_attempt'`).Scan(&def).Error)
	return def
}
