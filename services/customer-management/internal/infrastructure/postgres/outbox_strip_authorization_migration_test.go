package postgres

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Migration 000012 removes bearer tokens that earlier versions stored in outbox_events.headers
// (GAP-012), for every row status, and keeps the rest of the headers.
func TestMigration000012_StripsStoredAuthorization(t *testing.T) {
	require.NoError(t, sharedDB.Exec("CREATE DATABASE outbox_strip_mig").Error)
	t.Cleanup(func() { _ = sharedDB.Exec("DROP DATABASE IF EXISTS outbox_strip_mig WITH (FORCE)").Error })
	connStr := strings.Replace(sharedConnStr, "/testdb?", "/outbox_strip_mig?", 1)
	require.Contains(t, connStr, "outbox_strip_mig")

	_, file, _, _ := runtime.Caller(0)
	m, err := migrate.New("file://"+filepath.Join(filepath.Dir(file), "migrations"), connStr)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	db, err := gorm.Open(gormPostgres.Open(connStr), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })

	require.NoError(t, m.Migrate(11))
	insert := func(status, headers string) string {
		id := uuid.NewString()
		sql := "INSERT INTO outbox_events (id, routing_key, payload, headers, status) VALUES (?, 'k', '{}', ?::jsonb, ?)"
		if headers == "" {
			require.NoError(t, db.Exec("INSERT INTO outbox_events (id, routing_key, payload, status) VALUES (?, 'k', '{}', ?)", id, status).Error)
			return id
		}
		require.NoError(t, db.Exec(sql, id, headers, status).Error)
		return id
	}
	pending := insert("PENDING", `{"user":"alice","Authorization":"Bearer secret-1"}`)
	published := insert("PUBLISHED", `{"user":"bob","Authorization":"Bearer secret-2"}`)
	lower := insert("FAILED", `{"authorization":"Bearer secret-3"}`)
	clean := insert("PENDING", `{"user":"carol"}`)
	noHeaders := insert("PENDING", "")

	require.NoError(t, m.Steps(1)) // 000012

	headers := func(id string) string {
		var h *string
		require.NoError(t, db.Raw("SELECT headers::text FROM outbox_events WHERE id = ?", id).Row().Scan(&h))
		if h == nil {
			return "<null>"
		}
		return *h
	}
	assert.JSONEq(t, `{"user":"alice"}`, headers(pending))
	assert.JSONEq(t, `{"user":"bob"}`, headers(published))
	assert.JSONEq(t, `{}`, headers(lower))
	assert.JSONEq(t, `{"user":"carol"}`, headers(clean))
	assert.Equal(t, "<null>", headers(noHeaders))
	var leaked int64
	require.NoError(t, db.Raw("SELECT count(*) FROM outbox_events WHERE headers::text ILIKE '%secret%' OR headers::text ILIKE '%authorization%'").Scan(&leaked).Error)
	assert.Zero(t, leaked)

	// Down is a no-op: stripped tokens are not restored.
	require.NoError(t, m.Steps(-1))
	assert.JSONEq(t, `{"user":"alice"}`, headers(pending))
}

// Migration 000013 adds the partial index the outbox pruner uses to find PUBLISHED rows by age;
// its down drops it and the up creates it again.
func TestMigration000013_OutboxPublishedIndex(t *testing.T) {
	require.NoError(t, sharedDB.Exec("CREATE DATABASE outbox_pub_idx_mig").Error)
	t.Cleanup(func() { _ = sharedDB.Exec("DROP DATABASE IF EXISTS outbox_pub_idx_mig WITH (FORCE)").Error })
	connStr := strings.Replace(sharedConnStr, "/testdb?", "/outbox_pub_idx_mig?", 1)
	require.Contains(t, connStr, "outbox_pub_idx_mig")

	_, file, _, _ := runtime.Caller(0)
	m, err := migrate.New("file://"+filepath.Join(filepath.Dir(file), "migrations"), connStr)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	db, err := gorm.Open(gormPostgres.Open(connStr), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	indexDef := func() string {
		var def string
		require.NoError(t, db.Raw(`SELECT COALESCE(max(indexdef), '') FROM pg_indexes
			WHERE tablename = 'outbox_events' AND indexname = 'idx_outbox_published'`).Scan(&def).Error)
		return def
	}

	require.NoError(t, m.Migrate(12))
	assert.Empty(t, indexDef(), "the index does not exist before 000013")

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
