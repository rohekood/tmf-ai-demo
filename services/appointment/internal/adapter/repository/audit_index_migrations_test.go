package repository_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres" // the postgres:// driver
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/erasure"
)

// firstIndexVersion is the first of the audit lookup index migrations (000010 ... 000014), each one
// CREATE INDEX CONCURRENTLY file; the function migration that uses them follows (000015).
const firstIndexVersion = 10

// The index migrations and the function that uses them are the kit's rendering, in the order it
// returns them: each file is exactly the rendered Up or Down (one statement, no transaction, no
// lock_timeout: MIGRATIONS.md s.3), and the function migration turns IndexedLookup on.
func TestTheAuditLookupMigrationsAreTheKitsRendering(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("migrations", name))
		require.NoError(t, err)
		return string(b)
	}
	ms, err := erasure.AuditRedactIndexMigrations(auditRedactConfig())
	require.NoError(t, err)
	require.Len(t, ms, 5, "customer_id and order_id on original_data and new_data, and user_name")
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
	assert.Equal(t, previousUp, read(base+".down.sql"), "rolling back restores the rendering of 000008")
	assert.Contains(t, read("000008_audit_redact_subject.up.sql"), previousUp)
	assert.NotEqual(t, indexedUp, previousUp)
	files, err := filepath.Glob(filepath.Join("migrations", "*.up.sql"))
	require.NoError(t, err)
	assert.Len(t, files, fn, "no migration after the function one is expected here; extend this test when one is added")
}

// The upgrade from the previous version with audit rows in place: the indexes are built valid, the
// function re-rendered, and an erase redacts the same rows as before (same counts, nothing left).
func TestTheAuditLookupMigrationsKeepTheEraseResult(t *testing.T) {
	url := newDatabaseURL(t)
	dir, err := filepath.Abs("migrations")
	require.NoError(t, err)
	m, err := migrate.New("file://"+dir, url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	require.NoError(t, m.Migrate(firstIndexVersion-1), "the previous version")
	db := openDB(t, url)
	seedCrew(t, db)

	start := time.Date(2027, 1, 4, 9, 0, 0, 0, time.UTC)
	twin, subject, bystander := "aaaaaaaa-0000-4000-8000-000000000001", "aaaaaaaa-0000-4000-8000-000000000002", "aaaaaaaa-0000-4000-8000-000000000003"
	for i, c := range []string{twin, subject, bystander} {
		bookFor(t, db, fmt.Sprintf("%02d", i+1), "TECH-001", c, fmt.Sprintf("po-idx-%d", i+1), start.Add(time.Duration(i)*time.Hour))
	}
	residue := func(customer, order string) int64 {
		return count(t, db, `SELECT count(*) FROM audit.logged_actions
			WHERE (original_data::text ILIKE ? OR new_data::text ILIKE ? OR query ILIKE ? OR user_name ILIKE ?
			   OR original_data::text ILIKE ? OR new_data::text ILIKE ?)`,
			"%"+customer+"%", "%"+customer+"%", "%"+customer+"%", "%"+customer+"%", "%"+order+"%", "%"+order+"%")
	}
	redacted := func() int64 {
		return count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE (original_data->>'redacted' = 'true' OR new_data->>'redacted' = 'true')`)
	}
	_, err = anonymise(t, db, twin)
	require.NoError(t, err)
	require.Zero(t, residue(twin, "po-idx-1"), "erased by the scanning function")
	redactedByTwin := redacted()
	require.NotZero(t, redactedByTwin)

	require.NoError(t, m.Up(), "the index files run outside a transaction, then the function")
	assert.EqualValues(t, 5, count(t, db, `SELECT count(*) FROM pg_indexes WHERE schemaname = 'audit' AND tablename = 'logged_actions' AND indexname LIKE 'audit_redact_%'`))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid WHERE c.relname LIKE 'audit_redact_%' AND NOT i.indisvalid`))
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM pg_proc WHERE proname = 'redact_subject' AND prosrc LIKE '%original_data ->> ''customer_id''%'`),
		"the function reads through the indexed expressions")
	require.NotZero(t, residue(subject, "po-idx-2"))

	// An audit row that names the subject only as its actor (the customer's own write to another
	// customer's appointment): the indexed function must still reach it through user_name.
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		require.NoError(t, tx.Exec(`SELECT set_config('app.current_user', ?, true)`, subject).Error)
		return tx.Exec(`UPDATE appointments SET updated_at = updated_at + interval '1 minute' WHERE customer_id = ?`, bystander).Error
	}))
	const actorRows = `SELECT count(*) FROM audit.logged_actions WHERE user_name = ? AND new_data ->> 'customer_id' = ?`
	require.EqualValues(t, 1, count(t, db, actorRows, subject, bystander), "the subject is the actor of a row about the bystander")

	_, err = anonymise(t, db, subject)
	require.NoError(t, err)

	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, subject), "the actor name is pseudonymised")
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name LIKE 'erased-%' AND new_data ->> 'customer_id' = ?`, bystander),
		"the row keeps the bystander's data and only loses the actor name")
	assert.Zero(t, residue(subject, "po-idx-2"))
	assert.Equal(t, 2*redactedByTwin, redacted(), "the indexed function redacts as many rows as the scanning one did")
	assert.NotZero(t, residue(bystander, "po-idx-3"), "another customer's audit rows are left alone")

	// Rolling back past the function migration needs nothing: the older function works with the indexes.
	require.NoError(t, m.Steps(-1))
	bookFor(t, db, "04", "TECH-001", "aaaaaaaa-0000-4000-8000-000000000004", "po-idx-4", start.Add(5*time.Hour))
	_, err = anonymise(t, db, "aaaaaaaa-0000-4000-8000-000000000004")
	require.NoError(t, err)
	assert.Zero(t, residue("aaaaaaaa-0000-4000-8000-000000000004", "po-idx-4"))
	require.NoError(t, m.Migrate(firstIndexVersion-1), "each down drops its index")
	assert.Zero(t, count(t, db, `SELECT count(*) FROM pg_indexes WHERE schemaname = 'audit' AND indexname LIKE 'audit_redact_%'`))
}
