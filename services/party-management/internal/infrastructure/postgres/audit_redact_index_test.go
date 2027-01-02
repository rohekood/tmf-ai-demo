package postgres

import (
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
)

// firstIndexVersion is the first of the audit redaction lookup migrations (after 000021).
const firstIndexVersion = 22

// The index migrations and the function migration are the kit's rendering for this service's
// whitelist: one single-statement CONCURRENTLY file per index, in the kit's order, then the function
// with IndexedLookup, whose down restores the rendering of 000021 (MIGRATIONS.md s.3).
func TestAuditRedactIndexMigrationsAreTheKitsRendering(t *testing.T) {
	cfg := auditRedactConfig()
	idx, err := erasure.AuditRedactIndexMigrations(cfg)
	require.NoError(t, err)
	require.Len(t, idx, 11, "an id and a data column pair per key (customer_id, id, owner_id, party_id, related_party_id) and the actor")
	for i, m := range idx {
		base := fmt.Sprintf("%06d_%s", firstIndexVersion+i, m.Name)
		up, down := readMigration(t, base+".up.sql"), readMigration(t, base+".down.sql")
		assert.Equal(t, m.Up, up, base)
		assert.Equal(t, m.Down, down, base)
		assert.Contains(t, up, "CREATE INDEX CONCURRENTLY IF NOT EXISTS")
		assert.NotContains(t, up, "lock_timeout", "a CONCURRENTLY file holds one statement and is exempt (MIGRATIONS.md s.3)")
		assert.Equal(t, 1, strings.Count(up, ";"), "one statement, so golang-migrate runs it outside a transaction")
		assert.Equal(t, 1, strings.Count(down, ";"))
	}

	fn := fmt.Sprintf("%06d_audit_redact_indexed_lookup", firstIndexVersion+len(idx))
	indexed := cfg
	indexed.IndexedLookup = true
	upWant, _, err := erasure.AuditRedactMigration(indexed)
	require.NoError(t, err)
	prevWant, _, err := erasure.AuditRedactMigration(cfg)
	require.NoError(t, err)
	assert.Equal(t, upWant, readMigration(t, fn+".up.sql"))
	assert.Equal(t, prevWant, readMigration(t, fn+".down.sql"), "down restores the rendering of 000021")
	assert.NotEqual(t, upWant, prevWant)
	assert.NotContains(t, readMigration(t, fn+".up.sql"), "lock_timeout", "it only replaces a function")
}

// From a database at 000021 with audit rows in place, the new migrations leave an erase redacting
// the same rows to the same content, and build valid indexes. Rolling back past the function
// migration needs nothing: the older function works with the indexes (MIGRATIONS.md s.1).
func TestAuditRedactIndexMigrations_RedactTheSameRowsAsBefore(t *testing.T) {
	db, m := newMigrationDB(t)
	require.NoError(t, m.Migrate(21))
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	var ids []string
	for _, marker := range []string{"idxone", "idxtwo"} {
		ind := person(uuid.NewString(), marker)
		ids = append(ids, ind.ID)
		require.NoError(t, repo.CreateIndividual(asUser(ind.ID), ind))
		ind.FamilyName += "Changed"
		require.NoError(t, repo.UpdateIndividual(asUser("staff.bob"), ind))
	}
	require.NoError(t, db.Exec(`CREATE TABLE audit_snapshot AS SELECT * FROM audit.logged_actions`).Error)
	total := countOf(t, db, `SELECT count(*) FROM audit_snapshot WHERE table_name <> 'schema_migrations'`)
	require.Positive(t, total)

	redactAll := func() []string {
		for _, id := range ids {
			require.NoError(t, db.Exec(`SELECT audit.redact_subject(?, ?)`, id, "erased-"+id).Error)
		}
		var rows []string
		require.NoError(t, db.Raw(`SELECT to_jsonb(a)::text FROM audit.logged_actions a WHERE table_name <> 'schema_migrations' ORDER BY 1`).Scan(&rows).Error)
		return rows
	}
	reset := func() {
		require.NoError(t, db.Exec(`TRUNCATE audit.logged_actions`).Error)
		require.NoError(t, db.Exec(`INSERT INTO audit.logged_actions SELECT * FROM audit_snapshot`).Error)
	}
	before := redactAll()
	assert.NotEmpty(t, before)
	for _, id := range ids {
		assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions a WHERE replace(to_jsonb(a)::text, 'erased-' || ?::text, '') LIKE ?`, id, "%"+id+"%"), "nothing names the subject")
	}

	reset()
	version, dirty, err := m.Version()
	require.NoError(t, err)
	require.False(t, dirty)
	require.EqualValues(t, 21, version, "still at the version before the index migrations")
	require.NoError(t, m.Up())
	indexes := countOf(t, db, `SELECT count(*) FROM pg_indexes WHERE schemaname = 'audit' AND tablename = 'logged_actions' AND indexname LIKE 'audit_redact_%'`)
	assert.EqualValues(t, 11, indexes)
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid WHERE c.relname LIKE 'audit_redact_%' AND NOT i.indisvalid`))
	assert.Equal(t, total, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name <> 'schema_migrations'`), "the rows are as they were")
	assert.Equal(t, before, redactAll(), "the indexed function redacts the same rows to the same content")

	// Down past the function migration: the older function still redacts, with the indexes in place.
	reset()
	require.NoError(t, m.Steps(-1))
	assert.EqualValues(t, 11, countOf(t, db, `SELECT count(*) FROM pg_indexes WHERE schemaname = 'audit' AND indexname LIKE 'audit_redact_%'`))
	assert.Equal(t, before, redactAll(), "the scanning function works with the indexes")

	// And down through the indexes, then up again.
	require.NoError(t, m.Steps(-11))
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM pg_indexes WHERE schemaname = 'audit' AND indexname LIKE 'audit_redact_%'`))
	require.NoError(t, m.Up())
	assert.EqualValues(t, 11, countOf(t, db, `SELECT count(*) FROM pg_indexes WHERE schemaname = 'audit' AND indexname LIKE 'audit_redact_%'`))
}
