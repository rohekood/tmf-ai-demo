package erasure_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
)

func TestIntervalArg(t *testing.T) {
	assert.Equal(t, "7776000 seconds", erasure.IntervalArg(90*24*time.Hour))
}

func TestAuditRedactMigrationValidatesItsConfig(t *testing.T) {
	for name, cfg := range map[string]erasure.AuditRedactConfig{
		"role":      {AppRole: "app; DROP TABLE x"},
		"table":     {AppRole: "app", Tables: []erasure.AuditTable{{Name: "a b"}}},
		"id key":    {AppRole: "app", Tables: []erasure.AuditTable{{Name: "t", IDKeys: []string{"x'"}}}},
		"keep key":  {AppRole: "app", Tables: []erasure.AuditTable{{Name: "t", Keep: []string{"a-b"}}}},
		"duplicate": {AppRole: "app", Tables: []erasure.AuditTable{{Name: "t"}, {Name: "t"}}},
	} {
		_, _, err := erasure.AuditRedactMigration(cfg)
		assert.Error(t, err, name)
	}
}

func TestOutboxStatusMigrationValidatesItsConfig(t *testing.T) {
	ok := []string{"PENDING", "DEAD"}
	for name, cfg := range map[string]erasure.OutboxStatusConfig{
		"table":     {Table: "a b", Statuses: ok},
		"column":    {StatusColumn: "a;b", Statuses: ok},
		"status":    {Statuses: []string{"DEAD", "pending"}},
		"no DEAD":   {Statuses: []string{"PENDING"}},
		"no status": {},
	} {
		_, _, err := erasure.OutboxStatusMigration(cfg)
		assert.Error(t, err, name)
	}
	up, down, err := erasure.OutboxStatusMigration(erasure.OutboxStatusConfig{Table: "events", StatusColumn: "state", Statuses: ok})
	require.NoError(t, err)
	assert.Contains(t, up, "ALTER TABLE events ADD CONSTRAINT events_state_check")
	assert.Contains(t, down, "DROP CONSTRAINT IF EXISTS events_state_check")
}

func scrubConfig() erasure.OutboxScrubConfig {
	return erasure.OutboxScrubConfig{
		Match: `payload->>'id' = $1 OR payload->>'customer_id' = $1`,
		Keep:  `routing_key = 'evt.customer.deleted'`,
	}
}

func TestOutboxScrubStatementUsesTheServicesOwnNames(t *testing.T) {
	stmt, err := erasure.OutboxScrubStatement(erasure.OutboxScrubConfig{
		Table: "events", PayloadColumn: "body", StatusColumn: "state", CreatedColumn: "at",
		Relayable: []string{"NEW", "RETRY"}, Match: `body->>'id' = $1`,
	})
	require.NoError(t, err)
	assert.Contains(t, stmt, "UPDATE events")
	assert.Contains(t, stmt, "SET body = ")
	assert.Contains(t, stmt, "state IN ('NEW', 'RETRY')")
	assert.Contains(t, stmt, "at > now()")
	assert.Contains(t, stmt, "NOT COALESCE((false), false)", "no Keep expression: nothing is spared")
}

func TestOutboxScrubStatementValidatesItsConfig(t *testing.T) {
	good := scrubConfig()
	for name, mod := range map[string]func(*erasure.OutboxScrubConfig){
		"table":     func(c *erasure.OutboxScrubConfig) { c.Table = "a b" },
		"payload":   func(c *erasure.OutboxScrubConfig) { c.PayloadColumn = "a;" },
		"status":    func(c *erasure.OutboxScrubConfig) { c.StatusColumn = "a-b" },
		"created":   func(c *erasure.OutboxScrubConfig) { c.CreatedColumn = "1a" },
		"match":     func(c *erasure.OutboxScrubConfig) { c.Match = "payload->>'id' = 'x'" },
		"relayable": func(c *erasure.OutboxScrubConfig) { c.Relayable = []string{"pending"} },
	} {
		cfg := good
		mod(&cfg)
		_, err := erasure.OutboxScrubStatement(cfg)
		assert.Error(t, err, name)
	}
}

func TestTheTemplatesAreEmbeddedAndParse(t *testing.T) {
	up, down := erasure.LedgerMigration()
	assert.Contains(t, up, "CREATE TABLE IF NOT EXISTS erased_customers")
	assert.Contains(t, down, "DROP TABLE")
}

func TestAuditRedactMigrationRendersTheWhitelistAndTheGrant(t *testing.T) {
	up, down, err := erasure.AuditRedactMigration(erasure.AuditRedactConfig{
		AppRole: "tmf_quote",
		Tables: []erasure.AuditTable{
			{Name: "quotes", Keep: []string{"id", "state"}},
			{Name: "customers", IDKeys: []string{"id"}},
		},
	})
	require.NoError(t, err)
	assert.Contains(t, up, `$cfg${"customers":{"id_keys":["id"],"keep":[]},"quotes":{"id_keys":["customer_id"],"keep":["id","state"]}}$cfg$::jsonb`,
		"the per-table key whitelist; customer_id is the default id key and keep is never null")
	assert.Contains(t, up, "SECURITY DEFINER")
	assert.Contains(t, up, "SET search_path = pg_catalog, pg_temp", "a SECURITY DEFINER function pins its search_path")
	assert.Contains(t, up, "GRANT EXECUTE ON FUNCTION audit.redact_subject(text, text) TO tmf_quote;")
	assert.Contains(t, up, "GRANT USAGE ON SCHEMA audit TO tmf_quote;")
	assert.Contains(t, up, "REVOKE ALL ON FUNCTION audit.redact_subject(text, text) FROM PUBLIC;")
	assert.Contains(t, down, "DROP FUNCTION IF EXISTS audit.redact_subject(text, text);")

	up, _, err = erasure.AuditRedactMigration(erasure.AuditRedactConfig{AppRole: "tmf_quote"})
	require.NoError(t, err)
	assert.Contains(t, up, "$cfg${}$cfg$::jsonb", "no whitelist: every table is matched by customer_id and keeps nothing")
}

func TestOutboxStatusMigrationRendersTheConstraint(t *testing.T) {
	up, down, err := erasure.OutboxStatusMigration(erasure.OutboxStatusConfig{Statuses: []string{"PENDING", "PUBLISHED", "FAILED", "DEAD"}})
	require.NoError(t, err)
	assert.Contains(t, up, "CHECK (status IN ('PENDING', 'PUBLISHED', 'FAILED', 'DEAD')) NOT VALID;")
	assert.Contains(t, up, "VALIDATE CONSTRAINT outbox_events_status_check;")
	assert.Contains(t, down, "ALTER TABLE outbox_events DROP CONSTRAINT IF EXISTS outbox_events_status_check;")
}

func TestOutboxScrubStatementRendersTheDefaults(t *testing.T) {
	stmt, err := erasure.OutboxScrubStatement(erasure.OutboxScrubConfig{Match: "payload->>'id' = $1", Keep: "routing_key = 'evt.customer.deleted'"})
	require.NoError(t, err)
	for _, want := range []string{
		"UPDATE outbox_events", `SET payload = '{"redacted": true}'::jsonb`,
		"status IN ('PENDING', 'FAILED') THEN 'DEAD'", "status IN ('PENDING', 'FAILED', 'DEAD')",
		"status = 'PUBLISHED' AND created_at > now() - $2::interval", "(payload->>'id' = $1)",
		"NOT COALESCE((routing_key = 'evt.customer.deleted'), false)",
	} {
		assert.Contains(t, stmt, want)
	}
}
