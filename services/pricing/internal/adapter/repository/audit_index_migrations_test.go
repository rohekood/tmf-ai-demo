package repository_test

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/erasure"
)

// firstIndexVersion is the first of the audit lookup index migrations (000012 ... 000016), each one
// CREATE INDEX CONCURRENTLY file; the function migration that uses them follows (000017).
const firstIndexVersion = 12

const auditMigrationsDir = "../../../internal/infrastructure/postgres/migrations"

// currentAuditConfig is the configuration of migration 000010, the rendering the index migrations
// and the indexed function are built on: the whitelist with PseudonymiseActor.
func currentAuditConfig() erasure.AuditRedactConfig {
	return erasure.AuditRedactConfig{
		AppRole: "current_user", PseudonymiseActor: true,
		Tables: []erasure.AuditTable{
			{Name: "customer_tiers", IDKeys: []string{"id"}, Keep: []string{"tier", "updated_at", "source_updated_at"}},
			{Name: "pending_carts", Keep: []string{"cart_id", "version", "updated_at"}},
		},
	}
}

// The index migrations and the function that uses them are the kit's rendering, in the order it
// returns them: each index file is exactly the rendered Up or Down (one statement, no transaction, no
// lock_timeout: MIGRATIONS.md s.3), and the function migration turns IndexedLookup on.
func TestTheAuditLookupMigrationsAreTheKitsRendering(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(auditMigrationsDir, name))
		require.NoError(t, err)
		return string(b)
	}
	ms, err := erasure.AuditRedactIndexMigrations(currentAuditConfig())
	require.NoError(t, err)
	require.Len(t, ms, 5, "customer_id and id on original_data and new_data, and user_name")
	for i, m := range ms {
		base := fmt.Sprintf("%06d_%s", firstIndexVersion+i, m.Name)
		assert.Equal(t, m.Up, read(base+".up.sql"))
		assert.Equal(t, m.Down, read(base+".down.sql"))
		assert.NotContains(t, m.Up, "lock_timeout", "CONCURRENTLY holds no lock that blocks a write; the file holds one statement")
		assert.Contains(t, m.Up, "CREATE INDEX CONCURRENTLY IF NOT EXISTS")
		assert.Contains(t, m.Down, "DROP INDEX CONCURRENTLY IF EXISTS")
	}
	fn := firstIndexVersion + len(ms)
	cfg := currentAuditConfig()
	cfg.IndexedLookup = true
	indexedUp, _, err := erasure.AuditRedactMigration(cfg)
	require.NoError(t, err)
	previousUp, _, err := erasure.AuditRedactMigration(currentAuditConfig())
	require.NoError(t, err)
	base := fmt.Sprintf("%06d_audit_redact_indexed_lookup", fn)
	assert.Equal(t, indexedUp, read(base+".up.sql"))
	assert.Equal(t, previousUp, read(base+".down.sql"), "rolling back restores the function of 000010")
	assert.Equal(t, "SET LOCAL lock_timeout = '5s';\n\n"+previousUp, read("000010_audit_redact.up.sql"))
	assert.NotEqual(t, indexedUp, previousUp)
	files, err := filepath.Glob(filepath.Join(auditMigrationsDir, "*.up.sql"))
	require.NoError(t, err)
	assert.Len(t, files, fn, "no migration after the function one is expected here; extend this test when one is added")
}

// The upgrade from the previous version with audit rows in place: the indexes are built valid, the
// function re-rendered, and an erase redacts the same rows as before (same counts, nothing left).
func TestTheAuditLookupMigrationsKeepTheEraseResult(t *testing.T) {
	base := testDBURL()
	require.NotEmpty(t, base)
	adminDB, err := gorm.Open(gormPostgres.Open(base), &gorm.Config{})
	require.NoError(t, err)
	dbName := "migidx_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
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
	m, err := migrate.New("file://"+auditMigrationsDir, u.String())
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	require.NoError(t, m.Migrate(firstIndexVersion-1), "the previous version")
	db, err := gorm.Open(gormPostgres.Open(u.String()), &gorm.Config{})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})

	twin, subject, bystander := uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, c := range []string{twin, subject, bystander} {
		seeded(t, db, c)
	}
	residue := func(customer string) int64 {
		return countOf(t, db, `SELECT count(*) FROM audit.logged_actions
			WHERE (original_data::text ILIKE ? OR new_data::text ILIKE ? OR query ILIKE ? OR user_name ILIKE ?)`,
			"%"+customer+"%", "%"+customer+"%", "%"+customer+"%", "%"+customer+"%")
	}
	redacted := func() int64 {
		return countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE (original_data->>'redacted' = 'true' OR new_data->>'redacted' = 'true')`)
	}
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), twin))
	require.Zero(t, residue(twin), "erased by the scanning function")
	redactedByTwin := redacted()
	require.NotZero(t, redactedByTwin)

	require.NoError(t, m.Up(), "the index files run outside a transaction, then the function")
	assert.EqualValues(t, 5, countOf(t, db, `SELECT count(*) FROM pg_indexes WHERE schemaname = 'audit' AND tablename = 'logged_actions' AND indexname LIKE 'audit_redact_%'`))
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid WHERE c.relname LIKE 'audit_redact_%' AND NOT i.indisvalid`))
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM pg_proc WHERE proname = 'redact_subject' AND prosrc LIKE '%original_data ->> ''customer_id''%'`),
		"the function reads through the indexed expressions")
	require.NotZero(t, residue(subject))

	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), subject))

	assert.Zero(t, residue(subject))
	assert.Equal(t, 2*redactedByTwin, redacted(), "the indexed function redacts as many rows as the scanning one did")
	assert.NotZero(t, residue(bystander), "another customer's audit rows are left alone")

	// Rolling back past the function migration needs nothing: the older function works with the indexes.
	require.NoError(t, m.Steps(-1))
	last := uuid.NewString()
	seeded(t, db, last)
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), last))
	assert.Zero(t, residue(last))
	require.NoError(t, m.Migrate(firstIndexVersion-1), "each down drops its index")
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM pg_indexes WHERE schemaname = 'audit' AND indexname LIKE 'audit_redact_%'`))
}
