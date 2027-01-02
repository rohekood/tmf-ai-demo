package postgres

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/erasure"
)

// auditRedactConfig is the whitelist of migration 000016. A table keeps only its non-personal keys
// (state, type, timestamps); the contact, name, address, token, free text and every id but the
// subject's tombstone are dropped from the audit copies (PERSONAL_DATA.md 4.8).
func auditRedactConfig() erasure.AuditRedactConfig {
	ts := func(keep ...string) []string { return append([]string{"created_at", "updated_at"}, keep...) }
	return erasure.AuditRedactConfig{
		AppRole: "current_user", // the role that runs the migration is the role the service connects as
		Tables: []erasure.AuditTable{
			{Name: "customers", IDKeys: []string{"id"}, Keep: ts("status", "party_type", "valid_for_start", "valid_for_end")},
			{Name: "customer_accounts", Keep: ts("account_status", "account_type", "bill_format", "billing_cycle")},
			{Name: "credit_profiles", Keep: ts("valid_for_start", "valid_for_end")},
			{Name: "contact_mediums", Keep: ts("medium_type", "preferred", "valid_for_start", "valid_for_end")},
			{Name: "customer_characteristics", Keep: ts("value_type")},
			{Name: "privacy_consents", Keep: ts("consent_type", "status", "valid_for_start", "valid_for_end")},
			{Name: "related_parties", Keep: ts("role", "valid_for_start", "valid_for_end")},
			{Name: "payment_methods", Keep: ts("type", "is_default", "valid_for_start", "valid_for_end")},
			{Name: "market_segments", Keep: []string{"category"}},
			{Name: "customer_interactions", Keep: []string{"interaction_date", "channel", "type", "created_at"}},
			{Name: "tax_exemptions", Keep: ts("valid_for_start", "valid_for_end")},
			{Name: "applied_billing_rates", Keep: []string{"rate_type", "valid_for_start", "valid_for_end"}},
		},
	}
}

// The erasure migrations are rendered from the kit's templates, so every service has the same SQL
// (PERSONAL_DATA.md 4.13): a drift between the committed files and the kit fails here.
func TestErasureMigrationsAreTheKitsRenderedTemplates(t *testing.T) {
	status, err := erasure.OutboxStatusMigration(erasure.OutboxStatusConfig{
		Statuses:         []string{"PENDING", "PUBLISHED", "FAILED", "DEAD"},
		PreviousStatuses: []string{"PENDING", "PUBLISHED", "FAILED"},
	})
	require.NoError(t, err)
	up, down, err := erasure.AuditRedactMigration(auditRedactConfig())
	require.NoError(t, err)

	for file, want := range map[string]string{
		"000014_outbox_dead_status.up.sql":            status.Up,
		"000014_outbox_dead_status.down.sql":          status.Down,
		"000015_outbox_dead_status_validate.up.sql":   status.Validate,
		"000015_outbox_dead_status_validate.down.sql": status.ValidateDown,
		"000016_audit_redact_subject.up.sql":          up,
		"000016_audit_redact_subject.down.sql":        down,
	} {
		got, err := migrationSQL(file)
		require.NoError(t, err)
		assert.Equal(t, want, got, file)
	}
}

// 000018 re-creates audit.redact_subject with PseudonymiseActor: the same whitelist rendered with the
// opt-in, as a new migration because 000016 is applied. Its down restores the body 000016 created.
func TestErasureMigration000018IsTheKitsTemplateWithTheOptIn(t *testing.T) {
	cfg := auditRedactConfig()
	cfg.PseudonymiseActor = true
	up, _, err := erasure.AuditRedactMigration(cfg)
	require.NoError(t, err)
	got, err := migrationSQL("000018_audit_redact_pseudonymise_actor.up.sql")
	require.NoError(t, err)
	assert.Equal(t, up, got)
	assert.Contains(t, up, "PseudonymiseActor is on")
	previous, err := migrationSQL("000016_audit_redact_subject.up.sql")
	require.NoError(t, err)
	down, err := migrationSQL("000018_audit_redact_pseudonymise_actor.down.sql")
	require.NoError(t, err)
	assert.Equal(t, previous, down, "down restores the previous body")
}

// 000019 to 000023 are the kit's lookup indexes, one single-statement file each, and 000024 re-renders
// audit.redact_subject with IndexedLookup. Files equal the kit's rendering; a drift fails here.
func TestErasureIndexMigrationsAreTheKitsRenderedTemplates(t *testing.T) {
	cfg := auditRedactConfig()
	cfg.PseudonymiseActor = true
	ms, err := erasure.AuditRedactIndexMigrations(cfg)
	require.NoError(t, err)
	require.Len(t, ms, 5)
	for i, m := range ms {
		base := fmt.Sprintf("%06d_%s", 19+i, m.Name)
		up, err := migrationSQL(base + ".up.sql")
		require.NoError(t, err)
		assert.Equal(t, m.Up, up, base)
		down, err := migrationSQL(base + ".down.sql")
		require.NoError(t, err)
		assert.Equal(t, m.Down, down, base)
		assert.NotContains(t, up, "lock_timeout", "a CONCURRENTLY file holds the one statement")
	}
	cfg.IndexedLookup = true
	up, _, err := erasure.AuditRedactMigration(cfg)
	require.NoError(t, err)
	got, err := migrationSQL("000024_audit_redact_indexed_lookup.up.sql")
	require.NoError(t, err)
	assert.Equal(t, up, got)
	previous, err := migrationSQL("000018_audit_redact_pseudonymise_actor.up.sql")
	require.NoError(t, err)
	down, err := migrationSQL("000024_audit_redact_indexed_lookup.down.sql")
	require.NoError(t, err)
	assert.Equal(t, previous, down, "down restores the previous body")
}

// redactedAudit runs audit.redact_subject in a transaction it rolls back and returns what it did: the
// row count and every audit row after it, so two runs can be compared.
func redactedAudit(t *testing.T, db *gorm.DB, subject string) (int64, string) {
	t.Helper()
	var rows int64
	var snapshot string
	rollback := errors.New("rollback")
	err := db.Transaction(func(tx *gorm.DB) error {
		require.NoError(t, tx.Raw(`SELECT audit.redact_subject(?, 'erased-t')`, subject).Scan(&rows).Error)
		require.NoError(t, tx.Raw(`SELECT COALESCE(jsonb_agg(r ORDER BY r::text), '[]')::text FROM (SELECT to_jsonb(a) - 'action_tstamp_clk' - 'transaction_id' AS r FROM audit.logged_actions a WHERE a.table_name <> 'schema_migrations') t`).Scan(&snapshot).Error)
		return rollback
	})
	require.ErrorIs(t, err, rollback)
	return rows, snapshot
}

func TestErasureIndexMigrations_SameRedactionOnExistingAuditRows(t *testing.T) {
	mig, db := migrateOnFreshDatabase(t)
	require.NoError(t, mig.Migrate(18))
	for _, id := range []string{"c-1", "c-2"} {
		require.NoError(t, db.Exec(`INSERT INTO customers (id, name, status, party_id) VALUES (?, 'Name '||?, 'ACTIVE', 'p-'||?)`, id, id, id).Error)
		require.NoError(t, db.Exec(`INSERT INTO customer_accounts (id, customer_id, name, account_status) VALUES ('a-'||?, ?, 'acct', 'OPEN')`, id, id).Error)
		require.NoError(t, db.Exec(`UPDATE customers SET status = 'SUSPENDED' WHERE id = ?`, id).Error)
	}
	require.NoError(t, db.Exec(`UPDATE audit.logged_actions SET user_name = 'c-1' WHERE table_name = 'customers' AND new_data ->> 'id' = 'c-2' AND action = 'I'`).Error)
	var audited int
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions`).Scan(&audited).Error)
	require.Greater(t, audited, 4, "the fixture has audit rows")

	wantRows, wantSnapshot := redactedAudit(t, db, "c-1")
	require.Positive(t, wantRows)

	for range 5 {
		require.NoError(t, mig.Steps(1)) // 19 to 23: the indexes, built while the rows are there
	}
	for _, name := range []string{"audit_redact_original_customer_id", "audit_redact_new_customer_id", "audit_redact_original_id", "audit_redact_new_id", "audit_redact_user_name"} {
		assert.True(t, exists(t, db, `SELECT 1 FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid WHERE c.relname = '`+name+`' AND i.indisvalid AND i.indisready`), name)
	}
	gotRows, gotSnapshot := redactedAudit(t, db, "c-1")
	assert.Equal(t, wantRows, gotRows, "the indexes alone change nothing")
	assert.Equal(t, wantSnapshot, gotSnapshot)

	require.NoError(t, mig.Steps(1)) // 24
	assert.True(t, exists(t, db, `SELECT 1 FROM pg_proc WHERE proname = 'redact_subject' AND prosrc LIKE '%a.new_data ->> ''customer_id'' = p_subject%'`), "the function looks rows up by expression")
	gotRows, gotSnapshot = redactedAudit(t, db, "c-1")
	assert.Equal(t, wantRows, gotRows, "an indexed erase redacts the same rows")
	assert.Equal(t, wantSnapshot, gotSnapshot)

	// Rolling back past the function needs nothing; past the indexes drops them.
	require.NoError(t, mig.Steps(-1))
	gotRows, gotSnapshot = redactedAudit(t, db, "c-1")
	assert.Equal(t, wantRows, gotRows, "the older function works with the indexes")
	assert.Equal(t, wantSnapshot, gotSnapshot)
	for range 5 {
		require.NoError(t, mig.Steps(-1))
	}
	assert.False(t, exists(t, db, `SELECT 1 FROM pg_class WHERE relname LIKE 'audit_redact_%' AND relkind = 'i'`))
	require.NoError(t, mig.Up())
}

func migrateOnFreshDatabase(t *testing.T) (*migrate.Migrate, *gorm.DB) {
	t.Helper()
	ctx := context.Background()
	pg, err := tcpostgres.Run(ctx, "postgres:15",
		tcpostgres.WithDatabase("migdb"), tcpostgres.WithUsername("postgres"), tcpostgres.WithPassword("password"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).WithStartupTimeout(60*time.Second)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = pg.Terminate(ctx) })
	connStr, err := pg.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	_, file, _, _ := runtime.Caller(0)
	mig, err := migrate.New("file://"+filepath.Join(filepath.Dir(file), "migrations"), connStr)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = mig.Close() })
	db, err := gorm.Open(gormPostgres.Open(connStr), &gorm.Config{})
	require.NoError(t, err)
	return mig, db
}

func exists(t *testing.T, db *gorm.DB, query string) bool {
	t.Helper()
	var ok bool
	require.NoError(t, db.Raw("SELECT EXISTS ("+query+")").Scan(&ok).Error)
	return ok
}

func TestErasureMigrations_UpDownUp(t *testing.T) {
	mig, db := migrateOnFreshDatabase(t)
	require.NoError(t, mig.Migrate(13))
	// Rows from before the migration: every status the relay writes.
	for i, status := range []string{"PENDING", "PUBLISHED", "FAILED"} {
		require.NoError(t, db.Exec(`INSERT INTO outbox_events (id, routing_key, payload, status) VALUES (gen_random_uuid(), 'k', '{}', ?)`, status).Error, i)
	}
	assert.False(t, exists(t, db, `SELECT 1 FROM pg_constraint WHERE conname = 'outbox_events_status_check'`), "the table had no status constraint")

	require.NoError(t, mig.Steps(1)) // 14: the constraint, NOT VALID
	assert.True(t, exists(t, db, `SELECT 1 FROM pg_constraint WHERE conname = 'outbox_events_status_check' AND NOT convalidated`))
	require.NoError(t, db.Exec(`INSERT INTO outbox_events (id, routing_key, payload, status) VALUES (gen_random_uuid(), 'k', '{}', 'DEAD')`).Error, "DEAD is a status now")
	assert.Error(t, db.Exec(`INSERT INTO outbox_events (id, routing_key, payload, status) VALUES (gen_random_uuid(), 'k', '{}', 'BOGUS')`).Error)

	require.NoError(t, mig.Steps(1)) // 15: validated against the rows already there
	assert.True(t, exists(t, db, `SELECT 1 FROM pg_constraint WHERE conname = 'outbox_events_status_check' AND convalidated`))

	require.NoError(t, mig.Steps(1)) // 16
	assert.True(t, exists(t, db, `SELECT 1 FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = 'audit' AND p.proname = 'redact_subject' AND p.prosecdef`))

	require.NoError(t, mig.Steps(1)) // 17
	assert.True(t, exists(t, db, `SELECT 1 FROM information_schema.tables WHERE table_name = 'erasure_requests'`))
	assert.True(t, exists(t, db, `SELECT 1 FROM information_schema.triggers WHERE event_object_table = 'erasure_requests' AND trigger_name = 'audit_trigger'`))
	assert.Error(t, db.Exec(`INSERT INTO erasure_requests (request_id, customer_ref, id_encrypted, key_version, state, requested_by) VALUES ('a', 'r', 's', '1', 'bogus', 'self')`).Error, "the state is constrained")
	assert.Error(t, db.Exec(`INSERT INTO erasure_requests (request_id, customer_ref, id_encrypted, key_version, state, requested_by) VALUES ('z', 'r', 's', '1', 'committed', 'auth0|alice')`).Error,
		"requested_by holds a kind, never an identifier")
	require.NoError(t, db.Exec(`INSERT INTO erasure_requests (request_id, customer_ref, id_encrypted, key_version, state, requested_by) VALUES ('a', 'r', 's', '1', 'committed', 'self')`).Error)
	assert.Error(t, db.Exec(`INSERT INTO erasure_requests (request_id, customer_ref, id_encrypted, key_version, state, requested_by) VALUES ('b', 'r', 's', '1', 'committed', 'staff')`).Error,
		"one committed request per customer")
	require.NoError(t, db.Exec(`INSERT INTO erasure_requests (request_id, customer_ref, id_encrypted, key_version, state, requested_by) VALUES ('d', 'r', 's', '1', 'deleted', 'system')`).Error,
		"a deleted one does not count: its customer is gone")
	require.NoError(t, db.Exec(`INSERT INTO erasure_requests (request_id, customer_ref, id_encrypted, key_version, state, requested_by) VALUES ('c', 'r', 's', '1', 'voided', 'self')`).Error,
		"a voided one does not count")

	require.NoError(t, mig.Steps(1)) // 18
	assert.True(t, exists(t, db, `SELECT 1 FROM pg_proc WHERE proname = 'redact_subject' AND prosrc LIKE '%a.user_name = p_subject%'`), "redact_subject pseudonymises the actor")

	// Down all the way (the DEAD row must go first, as the template says), then up again.
	require.NoError(t, mig.Steps(-1)) // 18
	assert.True(t, exists(t, db, `SELECT 1 FROM pg_proc WHERE proname = 'redact_subject'`), "000016's body is back")
	require.NoError(t, mig.Steps(-1))
	assert.False(t, exists(t, db, `SELECT 1 FROM information_schema.tables WHERE table_name = 'erasure_requests'`))
	require.NoError(t, mig.Steps(-1))
	assert.False(t, exists(t, db, `SELECT 1 FROM pg_proc WHERE proname = 'redact_subject'`))
	require.NoError(t, mig.Steps(-1))
	require.NoError(t, db.Exec(`DELETE FROM outbox_events WHERE status = 'DEAD'`).Error)
	require.NoError(t, mig.Steps(-1))
	assert.True(t, exists(t, db, `SELECT 1 FROM pg_constraint WHERE conname = 'outbox_events_status_check'`), "the previous constraint is restored")
	assert.Error(t, db.Exec(`INSERT INTO outbox_events (id, routing_key, payload, status) VALUES (gen_random_uuid(), 'k', '{}', 'DEAD')`).Error)

	require.NoError(t, mig.Up())
}
