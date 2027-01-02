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

// firstIndexVersion is the first of the audit lookup index migrations (000013 ... 000017), each one
// CREATE INDEX CONCURRENTLY file; the function migration that uses them follows.
const firstIndexVersion = 13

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
	require.Len(t, ms, 5, "account_id and customer_id, each on original_data and new_data, and user_name")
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
	assert.Equal(t, previousUp, read(base+".down.sql"), "rolling back restores the rendering of 000012")
	assert.Equal(t, previousUp, read("000012_audit_redact_consents.up.sql"))
	assert.NotEqual(t, indexedUp, previousUp)
	files, err := filepath.Glob(filepath.Join(migrationsDir, "*.up.sql"))
	require.NoError(t, err)
	assert.Len(t, files, fn, "no migration after the function one is expected here; extend this test when one is added")
}

// The upgrade from the previous version with audit rows in place: the indexes are built valid, the
// function re-rendered, and an erase redacts the same rows as before (same counts, nothing left).
func TestTheAuditLookupMigrationsKeepTheEraseResult(t *testing.T) {
	base := strings.TrimSpace(dbURL)
	u, err := url.Parse(base)
	require.NoError(t, err)
	admin, err := gorm.Open(gormPostgres.Open(base), &gorm.Config{})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := admin.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	const name = "ap_audit_index_upgrade"
	require.NoError(t, admin.Exec("DROP DATABASE IF EXISTS "+name+" WITH (FORCE)").Error)
	require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
	t.Cleanup(func() { _ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)").Error })
	u.Path = "/" + name
	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", u.String())
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	db, err := gorm.Open(gormPostgres.Open(u.String()), &gorm.Config{})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})

	require.NoError(t, m.Migrate(firstIndexVersion-1), "the previous version")
	before := seed(t, db, "cust-"+uuid.NewString())
	after := seed(t, db, "cust-"+uuid.NewString())
	bystander := seed(t, db, "cust-"+uuid.NewString())
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), before.customer), "erased by the scanning function")
	auditOf := func(s seeded) int64 {
		var n int64
		require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE coalesce(new_data, original_data)->>'id' IN (?, ?, ?, ?)`,
			s.account.ID, s.payments[0].ID, s.payments[1].ID, s.consent.ID).Scan(&n).Error)
		return n
	}
	residue := func(s seeded) int64 {
		var n int64
		require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE coalesce(new_data, original_data)->>'id' IN (?, ?, ?, ?)
			AND (original_data::text ~ '(Ada|tok_ada|visa|cust-)' OR new_data::text ~ '(Ada|tok_ada|visa|cust-)' OR query IS NOT NULL OR user_name = ?)`,
			s.account.ID, s.payments[0].ID, s.payments[1].ID, s.consent.ID, s.customer).Scan(&n).Error)
		return n
	}
	twinAudit := auditOf(before) // the twin: an identical customer, erased by the scanning function
	wantCounts := confirmations(t, db, testKeys(t).CustomerRef(before.customer))[0].Counts
	require.Zero(t, residue(before))

	require.NoError(t, m.Up(), "the index files run outside a transaction, then the function")
	var invalid, indexes int
	require.NoError(t, db.Raw(`SELECT count(*) FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid WHERE c.relname LIKE 'audit_redact_%' AND NOT i.indisvalid`).Scan(&invalid).Error)
	require.NoError(t, db.Raw(`SELECT count(*) FROM pg_indexes WHERE schemaname = 'audit' AND tablename = 'logged_actions' AND indexname LIKE 'audit_redact_%'`).Scan(&indexes).Error)
	assert.Zero(t, invalid)
	assert.Equal(t, 5, indexes)
	var def string
	require.NoError(t, db.Raw(`SELECT pg_get_functiondef('audit.redact_subject(text, text)'::regprocedure)`).Scan(&def).Error)
	assert.Contains(t, def, "original_data ->> 'account_id'", "the function reads through the indexed expressions")

	preErase := auditOf(after)
	require.NotZero(t, residue(after), "the rows are there to redact")
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), after.customer), "erased by the indexed function")
	assert.Zero(t, residue(after))
	assert.GreaterOrEqual(t, auditOf(after), preErase, "no audit row is deleted; the erase's own updates only add rows")
	assert.Equal(t, twinAudit, auditOf(after), "the indexed function leaves the same audit rows as the scanning one did for an identical customer")
	gotCounts := confirmations(t, db, testKeys(t).CustomerRef(after.customer))[0].Counts
	assert.Equal(t, wantCounts, gotCounts, "the indexed function redacts the same number of rows")
	assert.NotZero(t, residue(bystander), "another customer's audit rows are left alone")

	// Rolling back past the function migration needs nothing: the older function works with the indexes.
	require.NoError(t, m.Steps(-1))
	last := seed(t, db, "cust-"+uuid.NewString())
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), last.customer))
	assert.Zero(t, residue(last))
	require.NoError(t, m.Migrate(firstIndexVersion-1), "each down drops its index")
	require.NoError(t, db.Raw(`SELECT count(*) FROM pg_indexes WHERE schemaname = 'audit' AND indexname LIKE 'audit_redact_%'`).Scan(&indexes).Error)
	assert.Zero(t, indexes)
}
