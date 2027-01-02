package repository_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
)

// firstIndexVersion is the first of the audit lookup index migrations (000010 ... 000012), each one
// CREATE INDEX CONCURRENTLY file; the function migration that uses them follows.
const firstIndexVersion = 10

// The index migrations and the function that uses them are the kit's rendering, in the order it
// returns them: each file is exactly the rendered Up or Down (one statement, no transaction, no
// lock_timeout: MIGRATIONS.md s.3), and the function migration turns IndexedLookup on.
func TestTheAuditLookupMigrationsAreTheKitsRendering(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(migrationsDir, name))
		require.NoError(t, err)
		return string(b)
	}
	ms, err := erasure.AuditRedactIndexMigrations(auditRedactConfig())
	require.NoError(t, err)
	require.Len(t, ms, 3, "customer_id on original_data and new_data, and user_name")
	for i, m := range ms {
		base := fmt.Sprintf("%06d_%s", firstIndexVersion+i, m.Name)
		assert.Equal(t, m.Up, read(base+".up.sql"))
		assert.Equal(t, m.Down, read(base+".down.sql"))
		assert.NotContains(t, m.Up, "lock_timeout", "CONCURRENTLY holds no lock that blocks a write; the file holds one statement")
		assert.Contains(t, m.Up, "CREATE INDEX CONCURRENTLY IF NOT EXISTS")
		assert.Contains(t, m.Down, "DROP INDEX CONCURRENTLY IF EXISTS")
	}
	fn := firstIndexVersion + len(ms)
	cfg := auditRedactConfig()
	cfg.IndexedLookup = true
	indexedUp, _, err := erasure.AuditRedactMigration(cfg)
	require.NoError(t, err)
	previousUp, _, err := erasure.AuditRedactMigration(auditRedactConfig())
	require.NoError(t, err)
	base := fmt.Sprintf("%06d_audit_redact_indexed_lookup", fn)
	assert.Equal(t, indexedUp, read(base+".up.sql"))
	assert.Equal(t, previousUp, read(base+".down.sql"), "rolling back restores the rendering of 000007")
	assert.Equal(t, previousUp, read("000007_audit_redact_subject.up.sql"))
	assert.NotEqual(t, indexedUp, previousUp)
	files, err := filepath.Glob(filepath.Join(migrationsDir, "*.up.sql"))
	require.NoError(t, err)
	assert.Len(t, files, fn+1, "one migration follows the function one (000014, the (text)-signature lookup, see erase_test.go); extend this test when another is added")
}

// The upgrade from the previous version with audit rows in place: the indexes are built valid, the
// function re-rendered, and an erase redacts the same rows as before (same counts, nothing left).
func TestTheAuditLookupMigrationsKeepTheEraseResult(t *testing.T) {
	url := freshDBURL(t, "agreement_audit_index_upgrade")
	m, err := migrate.New("file://"+migrationsDir, url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	require.NoError(t, m.Migrate(firstIndexVersion-1), "the previous version")
	db := openGorm(t, url)

	for _, c := range []string{"twin", "subject", "bystander"} {
		seedAgreement(t, db, c, "signed")
		seedAgreement(t, db, c, "awaiting")
	}
	residue := func(customer string) int64 {
		return count(t, db, `SELECT count(*) FROM audit.logged_actions
			WHERE (original_data::text ILIKE ? OR new_data::text ILIKE ? OR query ILIKE ? OR user_name ILIKE ?)`,
			"%"+customer+"%", "%"+customer+"%", "%"+customer+"%", "%"+customer+"%")
	}
	twin := erase(t, db, "twin")
	require.Zero(t, residue("twin"), "erased by the scanning function")

	require.NoError(t, m.Up(), "the index files run outside a transaction, then the function")
	assert.EqualValues(t, 3, count(t, db, `SELECT count(*) FROM pg_indexes WHERE schemaname = 'audit' AND tablename = 'logged_actions' AND indexname LIKE 'audit_redact_%'`))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid WHERE c.relname LIKE 'audit_redact_%' AND NOT i.indisvalid`))
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM pg_proc WHERE proname = 'redact_subject' AND prosrc LIKE '%original_data ->> ''customer_id''%'`),
		"the function reads through the indexed expressions")
	require.NotZero(t, residue("subject"))

	got := erase(t, db, "subject")

	assert.Zero(t, residue("subject"))
	assert.Equal(t, twin.Agreements, got.Agreements)
	assert.Equal(t, twin.AuditRows, got.AuditRows, "the indexed function redacts the same number of rows")
	assert.NotZero(t, residue("bystander"), "another customer's audit rows are left alone")

	// Rolling back past the function migration needs nothing: the older function works with the indexes.
	require.NoError(t, m.Steps(-2), "000014 (the (text)-signature lookup) and 000013 (the indexed function)")
	seedAgreement(t, db, "last", "signed")
	erase(t, db, "last")
	assert.Zero(t, residue("last"))
	require.NoError(t, m.Migrate(firstIndexVersion-1), "each down drops its index")
	assert.Zero(t, count(t, db, `SELECT count(*) FROM pg_indexes WHERE schemaname = 'audit' AND indexname LIKE 'audit_redact_%'`))
}
