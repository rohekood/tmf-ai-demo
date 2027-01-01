package erasure_test

import (
	"strings"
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
	prev := []string{"PENDING"}
	for name, cfg := range map[string]erasure.OutboxStatusConfig{
		"table":           {Table: "a b", Statuses: ok, PreviousStatuses: prev},
		"column":          {StatusColumn: "a;b", Statuses: ok, PreviousStatuses: prev},
		"constraint":      {ExistingConstraint: "a;b", Statuses: ok, PreviousStatuses: prev},
		"status":          {Statuses: []string{"DEAD", "pending"}, PreviousStatuses: prev},
		"previous status": {Statuses: ok, PreviousStatuses: []string{"pending"}},
		"no DEAD":         {Statuses: []string{"PENDING"}, PreviousStatuses: prev},
		"no status":       {PreviousStatuses: prev},
		"no previous":     {Statuses: ok},
		"previous DEAD":   {Statuses: ok, PreviousStatuses: ok},
	} {
		_, err := erasure.OutboxStatusMigration(cfg)
		assert.Error(t, err, name)
	}
	m, err := erasure.OutboxStatusMigration(erasure.OutboxStatusConfig{Table: "events", StatusColumn: "state", Statuses: ok, PreviousStatuses: prev})
	require.NoError(t, err)
	assert.Contains(t, m.Up, "ALTER TABLE events ADD CONSTRAINT events_state_check")
	assert.Contains(t, m.Down, "DROP CONSTRAINT IF EXISTS events_state_check")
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
	assert.NotContains(t, up, "user_name     =", "the default rendering leaves user_name alone")
	assert.NotContains(t, up, "by_data")
	assert.NotContains(t, up, "PseudonymiseActor")

	// The opt-in rewrites user_name on an exact match only (no LIKE, no lower()).
	optIn, optInDown, err := erasure.AuditRedactMigration(erasure.AuditRedactConfig{AppRole: "tmf_quote", PseudonymiseActor: true})
	require.NoError(t, err)
	assert.Contains(t, optIn, "user_name     = CASE WHEN a.user_name = p_subject THEN p_tombstone ELSE a.user_name END")
	assert.Contains(t, optIn, "PseudonymiseActor is on")
	assert.NotContains(t, optIn, "LIKE a.user_name")
	assert.Equal(t, down, optInDown)
	assert.NotEqual(t, up, optIn)

	up, _, err = erasure.AuditRedactMigration(erasure.AuditRedactConfig{AppRole: "tmf_quote"})
	require.NoError(t, err)
	assert.Contains(t, up, "$cfg${}$cfg$::jsonb", "no whitelist: every table is matched by customer_id and keeps nothing")
}

func TestOutboxStatusMigrationRendersTheConstraint(t *testing.T) {
	m, err := erasure.OutboxStatusMigration(erasure.OutboxStatusConfig{
		Statuses: []string{"PENDING", "PUBLISHED", "FAILED", "DEAD"}, PreviousStatuses: []string{"PENDING", "PUBLISHED", "FAILED"},
	})
	require.NoError(t, err)
	assert.Contains(t, m.Up, "CHECK (status IN ('PENDING', 'PUBLISHED', 'FAILED', 'DEAD')) NOT VALID;")
	assert.NotContains(t, m.Up, "VALIDATE", "the scan is a migration of its own")
	assert.Equal(t, 1, strings.Count(m.Up, "DROP CONSTRAINT IF EXISTS"), "default name: dropped once")
	assert.Contains(t, m.Validate, "ALTER TABLE outbox_events VALIDATE CONSTRAINT outbox_events_status_check;")
	assert.NotContains(t, m.Validate, "ADD CONSTRAINT")
	assert.Contains(t, m.Down, "DROP CONSTRAINT IF EXISTS outbox_events_status_check;")
	assert.Contains(t, m.Down, "CHECK (status IN ('PENDING', 'PUBLISHED', 'FAILED'));")
	assert.NotContains(t, m.Down, "'DEAD'", "the down migration restores the previous list")
	assert.NotEmpty(t, m.ValidateDown)
}

func TestOutboxStatusMigrationDropsAndRestoresANonDefaultConstraintName(t *testing.T) {
	m, err := erasure.OutboxStatusMigration(erasure.OutboxStatusConfig{
		Statuses: []string{"PENDING", "DEAD"}, PreviousStatuses: []string{"PENDING"}, ExistingConstraint: "chk_outbox_state",
	})
	require.NoError(t, err)
	assert.Contains(t, m.Up, "DROP CONSTRAINT IF EXISTS chk_outbox_state;")
	assert.Contains(t, m.Up, "DROP CONSTRAINT IF EXISTS outbox_events_status_check;", "a rerun drops the new one too")
	assert.Contains(t, m.Down, "ADD CONSTRAINT chk_outbox_state")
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

func TestAuditRedactIndexMigrationsRenderOneConcurrentStatementPerIndex(t *testing.T) {
	cfg := erasure.AuditRedactConfig{AppRole: "app", Tables: []erasure.AuditTable{
		{Name: "orders"}, {Name: "customers", IDKeys: []string{"id"}}, {Name: "tax", IDKeys: []string{"customer_id", "party_id"}},
	}}
	ms, err := erasure.AuditRedactIndexMigrations(cfg)
	require.NoError(t, err)
	var names []string
	for _, m := range ms {
		names = append(names, m.Name)
		assert.Equal(t, 1, strings.Count(m.Up, ";"), "one statement, no transaction: "+m.Name)
		assert.Equal(t, 1, strings.Count(m.Down, ";"), m.Name)
		assert.Contains(t, m.Up, "CREATE INDEX CONCURRENTLY IF NOT EXISTS "+m.Name+" ON audit.logged_actions (")
		assert.Contains(t, m.Down, "DROP INDEX CONCURRENTLY IF EXISTS audit."+m.Name+";")
		assert.NotContains(t, m.Up, "BEGIN")
		assert.NotContains(t, m.Up, "SET LOCAL", "a SET LOCAL would make the file a transaction")
	}
	assert.Equal(t, []string{
		"audit_redact_original_customer_id", "audit_redact_new_customer_id",
		"audit_redact_original_id", "audit_redact_new_id",
		"audit_redact_original_party_id", "audit_redact_new_party_id",
	}, names, "customer_id always, then every id key of a listed table, sorted; no user_name index by default")
	assert.Contains(t, ms[0].Up, "((original_data ->> 'customer_id'))")
	assert.Contains(t, ms[1].Up, "((new_data ->> 'customer_id'))")

	cfg.PseudonymiseActor = true
	ms, err = erasure.AuditRedactIndexMigrations(cfg)
	require.NoError(t, err)
	last := ms[len(ms)-1]
	assert.Equal(t, "audit_redact_user_name", last.Name)
	assert.Contains(t, last.Up, "ON audit.logged_actions (user_name);")

	ms, err = erasure.AuditRedactIndexMigrations(erasure.AuditRedactConfig{AppRole: "app"})
	require.NoError(t, err)
	assert.Len(t, ms, 2, "a service with no whitelist is matched by customer_id")

	_, err = erasure.AuditRedactIndexMigrations(erasure.AuditRedactConfig{AppRole: "a b"})
	assert.Error(t, err, "the config is validated as AuditRedactMigration does")
}

func TestIndexedLookupIsOptInAndLeavesTheDefaultRenderingAlone(t *testing.T) {
	cfg := erasure.AuditRedactConfig{AppRole: "app", Tables: []erasure.AuditTable{{Name: "customers", IDKeys: []string{"id"}}}}
	plain, _, err := erasure.AuditRedactMigration(cfg)
	require.NoError(t, err)
	assert.NotContains(t, plain, "Indexed lookup")
	assert.Contains(t, plain, "        WHERE EXISTS (\n", "the default WHERE is exactly what services already applied")

	cfg.IndexedLookup = true
	idx, down, err := erasure.AuditRedactMigration(cfg)
	require.NoError(t, err)
	assert.Contains(t, idx, "WHERE (a.original_data ->> 'customer_id' = p_subject OR a.new_data ->> 'customer_id' = p_subject OR a.original_data ->> 'id' = p_subject OR a.new_data ->> 'id' = p_subject) AND EXISTS (")
	assert.NotContains(t, idx, "user_name = p_subject")
	assert.Contains(t, down, "DROP FUNCTION")

	cfg.PseudonymiseActor = true
	both, _, err := erasure.AuditRedactMigration(cfg)
	require.NoError(t, err)
	assert.Contains(t, both, "WHERE a.original_data ->> 'customer_id' = p_subject OR a.new_data ->> 'customer_id' = p_subject OR a.original_data ->> 'id' = p_subject OR a.new_data ->> 'id' = p_subject OR a.user_name = p_subject\n")
}

func TestAuditRedactProbeSQLIsTheFunctionsCandidateQuery(t *testing.T) {
	cfg := erasure.AuditRedactConfig{AppRole: "app", PseudonymiseActor: true}
	probe, err := erasure.AuditRedactProbeSQL(cfg)
	require.NoError(t, err)
	assert.Equal(t, "SELECT a.ctid FROM audit.logged_actions AS a WHERE a.original_data ->> 'customer_id' = $1::text OR a.new_data ->> 'customer_id' = $1::text OR a.user_name = $1::text", probe)
	cfg.IndexedLookup = true
	up, _, err := erasure.AuditRedactMigration(cfg)
	require.NoError(t, err)
	assert.Contains(t, up, strings.ReplaceAll(strings.TrimPrefix(probe, "SELECT a.ctid FROM audit.logged_actions AS a WHERE "), "$1::text", "p_subject"))

	_, err = erasure.AuditRedactProbeSQL(erasure.AuditRedactConfig{AppRole: "a b"})
	assert.Error(t, err)
}
