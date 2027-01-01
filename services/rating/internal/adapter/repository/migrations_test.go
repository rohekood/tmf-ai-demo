package repository_test

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
	"tmf/services/rating/internal/adapter/repository"
)

// auditRedactConfig is what this service decides about the audit redaction: what a redacted
// charges row keeps (ids, order and usage references, amounts, state, dates: no personal column but
// customer_id, which is replaced by the tombstone id), with the actor pseudonymisation on.
func auditRedactConfig() erasure.AuditRedactConfig {
	return erasure.AuditRedactConfig{
		AppRole: "current_user", PseudonymiseActor: true,
		Tables: []erasure.AuditTable{{Name: "charges", Keep: []string{
			"id", "order_id", "item_key", "offering_id", "type", "quantity", "unit_minor", "net_minor", "tax_rate",
			"tax_minor", "gross_minor", "currency", "billed", "rated_at", "usage_id", "usage_type", "usage_date"}}},
	}
}

// The erasure migrations are the kit's templates, rendered once and committed: a template change in
// pkg/erasure that is not regenerated here would leave this service on the old SQL.
func TestErasureMigrations_AreTheKitsTemplatesRendered(t *testing.T) {
	dir := "migrations/"
	read := func(name string) string {
		b, err := os.ReadFile(dir + name)
		require.NoError(t, err)
		return string(b)
	}
	up, down := erasure.LedgerMigration()
	// MIGRATIONS.md s.3/s.5: a migration that locks a table sets lock_timeout first. The kit's
	// template has none yet (follow-up task), so the file is that line plus the template, byte for byte.
	const lockTimeout = "SET LOCAL lock_timeout = '5s';\n"
	upFile := read("000005_erased_customers.up.sql")
	assert.True(t, strings.HasPrefix(upFile, lockTimeout), "the up file sets lock_timeout first")
	assert.Equal(t, lockTimeout+up, upFile)
	// The down file drops the ledger, so MIGRATIONS.md s.4 wants a first-line `-- LOSSY:` comment;
	// the kit's template has none, so the file is that one line plus the template, byte for byte.
	lossy := read("000005_erased_customers.down.sql")
	require.True(t, strings.HasPrefix(lossy, "-- LOSSY:"), "a down file that drops data says so (MIGRATIONS.md s.4)")
	afterMarker := lossy[strings.Index(lossy, "\n")+1:]
	assert.True(t, strings.HasPrefix(afterMarker, lockTimeout), "lock_timeout follows the LOSSY marker")
	assert.Equal(t, lockTimeout+down, afterMarker, "below the marker the down file is lock_timeout plus the kit's template, unedited")

	auditUp, auditDown, err := erasure.AuditRedactMigration(auditRedactConfig())
	require.NoError(t, err)
	assert.Equal(t, auditUp, read("000006_audit_redact.up.sql"))
	assert.Equal(t, auditDown, read("000006_audit_redact.down.sql"))
	assert.Contains(t, auditUp, "PseudonymiseActor is on")
}

// Every column of charges is either kept in a redacted audit row or is the customer link: a column
// added later is redacted until someone decides it is not personal (it must be added to the
// whitelist and 000006 regenerated), never copied through by default.
func TestAuditWhitelist_CoversEveryNonPersonalChargeColumn(t *testing.T) {
	db := newDB(t)
	var cols []string
	require.NoError(t, db.Raw(`SELECT column_name FROM information_schema.columns WHERE table_name = 'charges' AND table_schema = 'public'`).Scan(&cols).Error)
	keep := map[string]bool{"customer_id": true}
	for _, k := range auditRedactConfig().Tables[0].Keep {
		keep[k] = true
	}
	for _, c := range cols {
		assert.True(t, keep[c], "charges.%s is neither kept nor the customer link: decide whether it is personal", c)
	}
	assert.Len(t, cols, len(keep))
}

// The outbox status column constrains its values and allows DEAD, the terminal status of a scrubbed
// row, so no status migration is needed (erasure.OutboxStatusMigration is for services without it).
func TestOutboxStatus_AllowsTheTerminalStatus(t *testing.T) {
	db := newDB(t)
	require.NoError(t, db.Exec(`INSERT INTO outbox_events (id, routing_key, payload, status) VALUES (gen_random_uuid(), 'k', '{}', ?)`, erasure.TerminalOutboxStatus).Error)
	assert.Equal(t, "DEAD", erasure.TerminalOutboxStatus)
	assert.Equal(t, repository.StatusDead, repository.OutboxEventStatus(erasure.TerminalOutboxStatus))
}

// 000005 and 000006 go up and down: the ledger table and the redaction functions come and go, and
// the audit schema the charges trigger writes to stays.
func TestMigrations000005And000006_DownThenUpRoundTrip(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	db := openDB(t, url)
	ledger := func() int64 {
		return countOf(t, db, `SELECT count(*) FROM information_schema.tables WHERE table_name = 'erased_customers'`)
	}
	redact := func() int64 {
		return countOf(t, db, `SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = 'audit' AND p.proname IN ('redact_subject', 'redact_row')`)
	}
	assert.EqualValues(t, 1, ledger())
	assert.EqualValues(t, 2, redact())

	require.NoError(t, repository.Steps(url, -2))
	assert.Zero(t, ledger())
	assert.Zero(t, redact())
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM information_schema.tables WHERE table_schema = 'audit' AND table_name = 'logged_actions'`))

	require.NoError(t, repository.Migrate(url))
	assert.EqualValues(t, 1, ledger())
	assert.EqualValues(t, 2, redact())
}
