package repository_test

import (
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMigrationsRoundTrip walks the schema up, down and up again: 000010 retains the stored validations and checks, 000009 adds the batch audit redaction, 000008 redacts audit copies, 000007 adds last_seen_at, 000006 echoes provideAlternative, 000005 lets a validation be partial, 000004 adds the stored checks
// and validations, 000003 the gazetteer, 000002 the audit trigger and 000001 the table, and each down undoes exactly its own.
func TestMigrationsRoundTrip(t *testing.T) {
	url := freshDBURL(t, "geo_migration_roundtrip")
	m, err := migrate.New(migrationsDir, url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	db := openGorm(t, url)

	count := func(query string, args ...any) int {
		var n int
		require.NoError(t, db.Raw(query, args...).Scan(&n).Error)
		return n
	}
	hasTable := func(schema, name string) bool {
		return count(`SELECT count(*) FROM information_schema.tables WHERE table_schema = ? AND table_name = ?`, schema, name) == 1
	}
	hasTrigger := func() bool {
		return count(`SELECT count(*) FROM pg_trigger WHERE tgname = 'audit_trigger_addresses'`) == 1
	}

	hasFunction := func() bool {
		return count(`SELECT count(*) FROM pg_proc WHERE proname = 'gazetteer_key'`) == 1
	}

	require.NoError(t, m.Up())
	assert.True(t, hasTable("public", "addresses"))
	assert.True(t, hasTable("audit", "logged_actions"))
	assert.True(t, hasTrigger(), "the register is audited")
	assert.True(t, hasTable("public", "gazetteer_ranges"))
	assert.True(t, hasFunction())

	assert.True(t, hasTable("public", "service_qualification_checks"))
	assert.True(t, hasTable("public", "service_qualification_items"))
	assert.True(t, hasTable("public", "address_validations"))

	hasColumn := func(name string) bool {
		return count(`SELECT count(*) FROM information_schema.columns WHERE table_name = 'address_validations' AND column_name = ?`, name) == 1
	}
	assert.True(t, hasColumn("missing"))
	assert.True(t, hasColumn("alternatives"))
	assert.True(t, hasColumn("provide_alternative"))
	hasRedact := func() bool {
		return count(`SELECT count(*) FROM pg_proc WHERE proname = 'redact_subject'`) == 1
	}
	hasBatchRedact := func() bool {
		return count(`SELECT count(*) FROM pg_proc WHERE proname = 'redact_subjects'`) == 1
	}
	hasLastSeen := func() bool {
		return count(`SELECT count(*) FROM information_schema.columns WHERE table_name = 'addresses' AND column_name = 'last_seen_at'`) == 1
	}
	hasUpdateTrigger := func() bool {
		return count(`SELECT count(*) FROM pg_trigger WHERE tgname = 'audit_trigger_addresses_update'`) == 1
	}
	assert.True(t, hasRedact() && hasBatchRedact())
	assert.True(t, hasLastSeen())
	assert.True(t, hasUpdateTrigger())
	hasValidationIndex := func() bool {
		return count(`SELECT count(*) FROM pg_indexes WHERE indexname = 'idx_address_validations_validation_date'`) == 1
	}
	whitelistHasChecks := func() bool {
		return count(`SELECT count(*) FROM pg_proc WHERE proname IN ('redact_subject', 'redact_subjects') AND prosrc LIKE '%service_qualification_items%'`) == 2
	}
	assert.True(t, hasValidationIndex() && whitelistHasChecks())
	require.NoError(t, m.Steps(-1), "000010 down")
	assert.False(t, hasValidationIndex())
	assert.False(t, whitelistHasChecks(), "000010 down puts back the whitelist of the register only")
	assert.True(t, hasRedact() && hasBatchRedact())
	require.NoError(t, m.Steps(1), "000010 up again")
	assert.True(t, hasValidationIndex() && whitelistHasChecks())
	require.NoError(t, m.Steps(-1), "000010 down")
	require.NoError(t, m.Steps(-1), "000009 down")
	assert.False(t, hasBatchRedact())
	assert.True(t, hasRedact(), "000009 down undoes only its own function")
	require.NoError(t, m.Steps(-1), "000008 down")
	assert.False(t, hasRedact())
	assert.True(t, hasLastSeen(), "000008 down undoes only its own function")
	require.NoError(t, m.Steps(-1), "000007 down")
	assert.False(t, hasLastSeen())
	assert.False(t, hasUpdateTrigger())
	assert.True(t, hasTrigger(), "the register is audited again by the one trigger")
	require.NoError(t, m.Steps(3), "000007, 000008 and 000009 up again")
	assert.True(t, hasLastSeen() && hasRedact() && hasBatchRedact() && hasUpdateTrigger())
	require.NoError(t, m.Steps(-3), "000009, 000008 and 000007 down")
	assert.True(t, hasColumn("missing"))
	require.NoError(t, m.Steps(-1), "000006 down")
	assert.False(t, hasColumn("provide_alternative"))
	assert.True(t, hasColumn("alternatives"), "000006 down undoes only its own column")
	require.NoError(t, m.Steps(1), "000006 up again")
	assert.True(t, hasColumn("provide_alternative"))
	require.NoError(t, m.Steps(-1), "000006 down")
	require.NoError(t, m.Steps(-1), "000005 down")
	assert.False(t, hasColumn("missing"))
	assert.False(t, hasColumn("alternatives"))
	assert.True(t, hasTable("public", "address_validations"))

	require.NoError(t, m.Steps(-1), "000004 down")
	assert.False(t, hasTable("public", "service_qualification_checks"))
	assert.False(t, hasTable("public", "service_qualification_items"))
	assert.False(t, hasTable("public", "address_validations"))
	assert.True(t, hasTable("public", "gazetteer_ranges"))

	require.NoError(t, m.Steps(-1), "000003 down")
	assert.False(t, hasTable("public", "gazetteer_ranges"))
	assert.False(t, hasFunction())
	assert.True(t, hasTable("audit", "logged_actions"))

	require.NoError(t, m.Steps(-1), "000002 down")
	assert.True(t, hasTable("public", "addresses"))
	assert.False(t, hasTable("audit", "logged_actions"))
	assert.False(t, hasTrigger())

	require.NoError(t, m.Steps(-1), "000001 down")
	assert.False(t, hasTable("public", "addresses"))

	require.NoError(t, m.Up())
	assert.True(t, hasTable("public", "addresses"))
	assert.True(t, hasTrigger())
	assert.True(t, hasTable("public", "gazetteer_ranges"))
	assert.True(t, hasTable("public", "address_validations"))
}

// Every table of the public schema is audited: a table added later without the trigger fails here.
func TestEveryTableIsAudited(t *testing.T) {
	db := migratedDB(t, "geo_audit_coverage")
	var unaudited []string
	require.NoError(t, db.Raw(`SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relkind = 'r' AND c.relname <> 'schema_migrations'
		AND NOT EXISTS (SELECT 1 FROM pg_trigger t WHERE t.tgrelid = c.oid AND t.tgname = 'audit_trigger_' || c.relname)`).Scan(&unaudited).Error)
	assert.Empty(t, unaudited)
}
