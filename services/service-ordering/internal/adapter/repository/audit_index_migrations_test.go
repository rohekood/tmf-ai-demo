package repository_test

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
	"tmf/services/service-ordering/internal/adapter/repository"
)

// The audit lookup migrations: five CREATE INDEX CONCURRENTLY files (000012 to 000016), then the
// function migration that uses them (000017).
const (
	auditIndexBase     = 12
	auditIndexFunction = 17
	beforeAuditIndexes = 11
)

// The index migrations and the function that uses them are the kit's rendering, in the order it
// returns them: each index file is exactly the rendered Up or Down (one statement, no transaction,
// no lock_timeout: MIGRATIONS.md s.3), and the function migration turns IndexedLookup on.
func TestTheAuditLookupMigrationsAreTheKitsRendering(t *testing.T) {
	ms, err := erasure.AuditRedactIndexMigrations(auditRedactConfig())
	require.NoError(t, err)
	require.Len(t, ms, auditIndexFunction-auditIndexBase, "customer_id and service_order_id on original_data and new_data, and user_name")
	for i, m := range ms {
		base := fmt.Sprintf("%06d_%s", auditIndexBase+i, m.Name)
		assert.Equal(t, m.Up, readMigration(t, base+".up.sql"))
		assert.Equal(t, m.Down, readMigration(t, base+".down.sql"))
		assert.NotContains(t, m.Up, "lock_timeout", "CONCURRENTLY holds no lock that blocks a write; the file holds one statement")
		assert.Contains(t, m.Up, "CREATE INDEX CONCURRENTLY IF NOT EXISTS")
		assert.Contains(t, m.Down, "DROP INDEX CONCURRENTLY IF EXISTS")
	}
	cfg := auditRedactConfig()
	cfg.IndexedLookup = true
	indexedUp, _, err := erasure.AuditRedactMigration(cfg)
	require.NoError(t, err)
	previousUp, _, err := erasure.AuditRedactMigration(auditRedactConfig())
	require.NoError(t, err)
	base := fmt.Sprintf("%06d_audit_redact_indexed_lookup", auditIndexFunction)
	assert.Equal(t, lockTimeout+indexedUp, readMigration(t, base+".up.sql"))
	assert.Equal(t, readMigration(t, "000011_audit_redact_subject.up.sql"), readMigration(t, base+".down.sql"),
		"rolling back restores the rendering of 000011")
	assert.NotEqual(t, indexedUp, previousUp)
	for _, name := range []string{"up", "down"} {
		_, err := os.Stat("migrations/" + fmt.Sprintf("%06d_audit_redact_indexed_lookup.%s.sql", auditIndexFunction+1, name))
		assert.True(t, os.IsNotExist(err), "no migration after the function one is expected here; extend this test when one is added")
	}
}

// The upgrade from the previous version with audit rows in place: the indexes are built valid, the
// function re-rendered, and an erase redacts the same rows as before.
func TestTheAuditLookupMigrationsKeepTheEraseResult(t *testing.T) {
	url := newDatabaseURL(t)
	m, err := migrate.New("file://migrations", url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	require.NoError(t, m.Migrate(beforeAuditIndexes), "the previous version")
	db := openDB(t, url)
	f := eraseFixture{fixture: fixture{
		db:   db,
		repo: repository.NewRepo(db),
		run: func(fn func(context.Context) error) error {
			return repository.NewTransactionManager(db).Run(context.Background(), fn)
		},
	}, er: repository.NewErasureRepo(db, testKeys, 7*24*time.Hour)}

	twin, subject, bystander := "cust-twin", "cust-subject", "cust-bystander"
	for i, c := range []string{twin, subject, bystander} {
		f.order(t, fmt.Sprintf("ext-%d", i), c, c)
	}
	residue := func(customer string) int64 {
		return f.count(t, `SELECT count(*) FROM audit.logged_actions
			WHERE original_data::text LIKE ? OR new_data::text LIKE ? OR query LIKE ? OR user_name = ?`,
			"%"+customer+"%", "%"+customer+"%", "%"+customer+"%", customer)
	}
	scanned, err := f.erase(t, twin)
	require.NoError(t, err)
	require.Positive(t, scanned.AuditRows)
	require.Zero(t, residue(twin), "erased by the scanning function")

	require.NoError(t, m.Up(), "the index files run outside a transaction, then the function")
	assert.EqualValues(t, 5, f.count(t, `SELECT count(*) FROM pg_indexes WHERE schemaname = 'audit' AND tablename = 'logged_actions' AND indexname LIKE 'audit_redact_%'`))
	assert.Zero(t, f.count(t, `SELECT count(*) FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid WHERE c.relname LIKE 'audit_redact_%' AND NOT i.indisvalid`))
	assert.EqualValues(t, 1, f.count(t, `SELECT count(*) FROM pg_proc WHERE proname = 'redact_subject' AND prosrc LIKE '%original_data ->> ''customer_id''%'`),
		"the function reads through the indexed expressions")
	require.NotZero(t, residue(subject))
	const redacted = `(original_data ->> 'redacted' = 'true' OR new_data ->> 'redacted' = 'true')`
	const withQuery = `SELECT count(*) FROM audit.logged_actions WHERE query IS NOT NULL AND `
	require.NotZero(t, f.count(t, withQuery+`(new_data ->> 'customer_id' = ? OR original_data ->> 'customer_id' = ?)`, subject, subject),
		"the subject's audit rows carry the statement text before the erase")

	indexed, err := f.erase(t, subject)
	require.NoError(t, err)

	assert.Zero(t, residue(subject))
	assert.NotZero(t, f.count(t, `SELECT count(*) FROM audit.logged_actions WHERE `+redacted), "the erase redacted audit rows")
	assert.Zero(t, f.count(t, withQuery+redacted), "the indexed function nulls the statement text of every row it redacts")
	assert.NotZero(t, f.count(t, withQuery+`new_data ->> 'customer_id' = ?`, bystander), "another customer's statement text is left alone")
	assert.Equal(t, scanned, indexed, "the indexed function redacts as many rows as the scanning one did, and erases the same")
	assert.NotZero(t, residue(bystander), "another customer's audit rows are left alone")

	// Rolling back past the function migration needs nothing: the older function works with the indexes.
	require.NoError(t, m.Steps(-1))
	last := "cust-last"
	f.order(t, "ext-last", last, last)
	_, err = f.erase(t, last)
	require.NoError(t, err)
	assert.Zero(t, residue(last))
	require.NoError(t, m.Migrate(beforeAuditIndexes), "each down drops its index")
	assert.Zero(t, f.count(t, `SELECT count(*) FROM pg_indexes WHERE schemaname = 'audit' AND indexname LIKE 'audit_redact_%'`))
}
