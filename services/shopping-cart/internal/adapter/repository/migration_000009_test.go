package repository_test

import (
	"encoding/json"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/erasure"
)

const migrationsDir = "../../../internal/infrastructure/postgres/migrations/"

// The erasure migrations are the kit's templates, rendered once and committed: a template change in
// pkg/erasure that is not regenerated here would leave this service on the old SQL. The audit
// whitelist is the one place the service decides: what a redacted row keeps.
func TestErasureMigrations_AreTheKitsTemplatesRendered(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(migrationsDir + name)
		require.NoError(t, err)
		return string(b)
	}
	up, down := erasure.LedgerMigration()
	assert.Equal(t, up, read("000008_erased_customers.up.sql"))
	assert.Equal(t, down, read("000008_erased_customers.down.sql"))

	auditUp, auditDown, err := erasure.AuditRedactMigration(auditRedactConfig())
	require.NoError(t, err)
	assert.Equal(t, auditUp, read("000009_audit_redact.up.sql"))
	assert.Equal(t, auditDown, read("000009_audit_redact.down.sql"))
}

// auditRedactConfig is what this service decides about the audit redaction: what a redacted row
// keeps. 000009 renders it as is; 000010 renders it with the opt-in.
func auditRedactConfig() erasure.AuditRedactConfig {
	return erasure.AuditRedactConfig{
		AppRole: "current_user",
		Tables: []erasure.AuditTable{
			{Name: "carts", Keep: []string{"id", "status", "version", "total_price_amount", "total_price_currency", "total_net_amount",
				"total_tax_amount", "tax_rate", "total_one_time_amount", "total_one_time_net_amount", "total_one_time_tax_amount",
				"one_time_tax_rate", "valid_for_end", "created_at", "updated_at"}},
			// A cart item has no customer column: its audit rows are found by the id of their cart.
			{Name: "cart_items", IDKeys: []string{"cart_id"}, Keep: []string{"id", "offering_id", "quantity", "unit_amount", "currency",
				"tax_rate", "one_time_unit_amount", "one_time_tax_rate", "one_time_net_amount", "one_time_tax_amount", "created_at"}},
		},
	}
}

// 000010 re-creates audit.redact_subject with PseudonymiseActor (PERSONAL_DATA.md 4.8): the same
// whitelist rendered with the opt-in, as a new migration because 000009 is applied. Its down
// restores the body 000009 created, so it is 000009's up.
func TestErasureMigration000010_IsTheKitsTemplateWithTheOptIn(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(migrationsDir + name)
		require.NoError(t, err)
		return string(b)
	}
	cfg := auditRedactConfig()
	cfg.PseudonymiseActor = true
	up, _, err := erasure.AuditRedactMigration(cfg)
	require.NoError(t, err)
	assert.Equal(t, up, read("000010_audit_redact_pseudonymise_actor.up.sql"))
	assert.Contains(t, up, "PseudonymiseActor is on")
	assert.Equal(t, read("000009_audit_redact.up.sql"), read("000010_audit_redact_pseudonymise_actor.down.sql"), "down restores the previous body")
}

// Every column an audited table has is either kept by the whitelist or deliberately dropped: a new
// column added to carts or cart_items later must be classified, so this lists them. Dropped: the
// customer link (replaced by the tombstone), the item's configuration (may carry a place id) and the
// item's price alterations (migration 000011): discount names and amounts from Pricing, not personal
// data, but the 000009 whitelist is not widened by a new migration for a column the audit copy does not
// need (PERSONAL_DATA.md 4.8: an audit copy keeps only what it must), so the copy drops them.
func TestErasureAuditWhitelist_CoversEveryColumnOrDropsItOnPurpose(t *testing.T) {
	db := setupDB(t)
	dropped := map[string]map[string]bool{
		"carts":      {"customer_id": true},
		"cart_items": {"cart_id": true, "product_config": true, "price_alterations": true},
	}
	whitelist := erasureAuditKeep(t)
	for table, keep := range whitelist {
		var columns []string
		require.NoError(t, db.Raw(`SELECT column_name FROM information_schema.columns WHERE table_schema = 'public' AND table_name = ?`, table).Scan(&columns).Error)
		require.NotEmpty(t, columns)
		for _, c := range columns {
			assert.True(t, keep[c] || dropped[table][c], "%s.%s is neither kept nor dropped on purpose by migration 000009", table, c)
		}
	}
}

func erasureAuditKeep(t *testing.T) map[string]map[string]bool {
	t.Helper()
	b, err := os.ReadFile(migrationsDir + "000009_audit_redact.up.sql")
	require.NoError(t, err)
	const open, closing = "v_tables constant jsonb := $cfg$", "$cfg$::jsonb;"
	s := string(b)
	i := strings.Index(s, open)
	require.GreaterOrEqual(t, i, 0)
	s = s[i+len(open):]
	s = s[:strings.Index(s, closing)]
	var cfg map[string]struct {
		Keep []string `json:"keep"`
	}
	require.NoError(t, json.Unmarshal([]byte(s), &cfg))
	out := map[string]map[string]bool{}
	for table, c := range cfg {
		out[table] = map[string]bool{}
		for _, k := range c.Keep {
			out[table][k] = true
		}
	}
	return out
}

// The outbox status column has no CHECK constraint, so the terminal status the scrub writes (DEAD)
// needs no status migration (erasure.OutboxStatusMigration is for services that constrain it).
func TestOutboxStatus_IsUnconstrainedSoDeadNeedsNoMigration(t *testing.T) {
	db := setupDB(t)
	assert.Zero(t, count(t, db, `SELECT count(*) FROM pg_constraint c JOIN pg_class r ON r.oid = c.conrelid
		WHERE r.relname = 'outbox_events' AND c.contype = 'c'`))
	require.NoError(t, db.Exec(`INSERT INTO outbox_events (id, topic, payload, status) VALUES (gen_random_uuid(), 't', '{}', ?)`, erasure.TerminalOutboxStatus).Error)
}

// 000008 and 000009 go up and down: the ledger table and the redaction functions come and go, and the
// audit schema the cart tables' triggers write to stays.
func TestMigrations000008And000009_DownThenUpRoundTrip(t *testing.T) {
	base := os.Getenv("DB_URL")
	require.NotEmpty(t, base)
	adminDB, err := gorm.Open(gormPostgres.Open(base), &gorm.Config{})
	require.NoError(t, err)
	dbName := "mig89_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	require.NoError(t, adminDB.Exec("CREATE DATABASE "+dbName).Error)
	t.Cleanup(func() {
		require.NoError(t, adminDB.Exec("DROP DATABASE "+dbName+" WITH (FORCE)").Error)
		if sqlDB, err := adminDB.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	u, err := url.Parse(base)
	require.NoError(t, err)
	u.Path = "/" + dbName
	m, err := migrate.New("file://"+migrationsDir, u.String())
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	db, err := gorm.Open(gormPostgres.Open(u.String()), &gorm.Config{})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	ledger := func() int64 {
		return count(t, db, `SELECT count(*) FROM information_schema.tables WHERE table_name = 'erased_customers'`)
	}
	redact := func() int64 {
		return count(t, db, `SELECT count(*) FROM pg_proc WHERE proname IN ('redact_subject', 'redact_row')`)
	}

	require.NoError(t, m.Up())
	require.NoError(t, m.Migrate(10), "000011 (price_alterations) is not part of this test")
	assert.EqualValues(t, 1, ledger())
	assert.EqualValues(t, 2, redact())

	require.NoError(t, m.Steps(-3), "000010, 000009 and 000008 down")
	assert.Zero(t, ledger())
	assert.Zero(t, redact())
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM information_schema.tables WHERE table_schema = 'audit' AND table_name = 'logged_actions'`))

	require.NoError(t, m.Steps(3), "all three up again")
	assert.EqualValues(t, 1, ledger())
	assert.EqualValues(t, 2, redact())
}
