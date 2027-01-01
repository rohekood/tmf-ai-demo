package pgtest_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
)

func mustExec(t *testing.T, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, q string, args ...any) {
	t.Helper()
	_, err := db.ExecContext(context.Background(), q, args...)
	require.NoError(t, err, q)
}

func count(t *testing.T, db *sql.DB, q string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRow(q, args...).Scan(&n), q)
	return n
}

// ---- tombstone ledger -------------------------------------------------------------------------

func TestLedgerMigrationAndStatements(t *testing.T) {
	db := freshDB(t, "ledger")
	up, down := erasure.LedgerMigration()
	mustExec(t, db, up)
	mustExec(t, db, up) // re-running a migration snippet is harmless

	ref := testKeys(t).CustomerRef("customer-1")
	assert.False(t, exists(t, db, ref))
	mustExec(t, db, erasure.LedgerInsertSQL, ref)
	mustExec(t, db, erasure.LedgerInsertSQL, ref) // a rerun of the erase changes nothing
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM erased_customers`))
	assert.True(t, exists(t, db, ref))
	assert.False(t, exists(t, db, "other"))

	mustExec(t, db, `UPDATE erased_customers SET erased_at = now() - interval '100 days'`)
	mustExec(t, db, erasure.LedgerInsertSQL, "recent")
	mustExec(t, db, erasure.LedgerPruneSQL, erasure.IntervalArg(90*24*time.Hour))
	assert.False(t, exists(t, db, ref), "past its retention")
	assert.True(t, exists(t, db, "recent"))

	mustExec(t, db, down)
	_, err := db.Exec(erasure.LedgerCheckSQL, ref)
	assert.Error(t, err, "the table is gone")
}

func exists(t *testing.T, db *sql.DB, ref string) bool {
	t.Helper()
	var ok bool
	require.NoError(t, db.QueryRow(erasure.LedgerCheckSQL, ref).Scan(&ok))
	return ok
}

// ---- audit redaction ---------------------------------------------------------------------------

// auditDDL loads the audit schema the services really have: customer-management's migration
// 000002, so the template is tested against the genuine table and trigger function.

func auditDDL(t *testing.T) string {
	t.Helper()
	p := filepath.Join("..", "..", "..", "services", "customer-management", "internal", "infrastructure", "postgres", "migrations", "000002_add_audit_log.up.sql")
	b, err := os.ReadFile(p)
	require.NoError(t, err)
	return string(b)
}

func auditFixture(t *testing.T, name string) (*sql.DB, *sql.DB) {
	t.Helper()
	db := freshDB(t, name)
	mustExec(t, db, auditDDL(t))
	mustExec(t, db, `CREATE ROLE `+name+`_app LOGIN PASSWORD 'app' NOSUPERUSER`)
	mustExec(t, db, `CREATE TABLE orders (id text PRIMARY KEY, customer_id text, state text, amount int, contact_email text)`)
	mustExec(t, db, `CREATE TRIGGER audit_orders AFTER INSERT OR UPDATE OR DELETE ON orders FOR EACH ROW EXECUTE FUNCTION audit.if_modified_func()`)
	mustExec(t, db, `GRANT ALL ON orders TO `+name+`_app`)

	cs, err := pgxConnString(postgresURL(t), name)
	require.NoError(t, err)
	u := strings.Replace(cs, "kit:kit@", name+"_app:app@", 1)
	app, err := sql.Open("pgx", u)
	require.NoError(t, err)
	t.Cleanup(func() { _ = app.Close() })
	return db, app
}

func auditConfig(role string) erasure.AuditRedactConfig {
	return erasure.AuditRedactConfig{
		AppRole: role,
		Tables: []erasure.AuditTable{
			{Name: "orders", Keep: []string{"id", "state", "amount"}},
			{Name: "customers", IDKeys: []string{"id"}, Keep: []string{"state"}},
			{Name: "tax_exemptions", IDKeys: []string{"customer_id", "party_id"}},
		},
	}
}

func insertAudit(t *testing.T, db *sql.DB, table, action string, orig, next any) {
	t.Helper()
	var o, n any
	if orig != nil {
		b, _ := json.Marshal(orig)
		o = string(b)
	}
	if next != nil {
		b, _ := json.Marshal(next)
		n = string(b)
	}
	mustExec(t, db, `INSERT INTO audit.logged_actions (schema_name, table_name, user_name, transaction_id, action, original_data, new_data, query)
	                 VALUES ('public', $1, 'alice', 42, $2, $3::jsonb, $4::jsonb, 'UPDATE ... personal text')`, table, action, o, n)
}

func TestAuditRedactSubjectRedactsInPlaceThroughTheSecurityDefinerFunction(t *testing.T) {
	db, app := auditFixture(t, "audit1")
	up, down, err := erasure.AuditRedactMigration(auditConfig("audit1_app"))
	require.NoError(t, err)
	mustExec(t, db, up)

	// The application role has no privilege on the table...
	_, err = app.Exec(`SELECT 1 FROM audit.logged_actions`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "permission denied")
	// ...and cannot call the helper, only the entry point.
	_, err = app.Exec(`SELECT audit.redact_row('{}'::jsonb, '[]'::jsonb, '[]'::jsonb, 'a', 'b')`)
	require.Error(t, err)

	insertAudit(t, db, "orders", "U",
		map[string]any{"id": "o-1", "customer_id": "cust-1", "state": "OPEN", "amount": 5, "contact_email": "a@example.com"},
		map[string]any{"id": "o-1", "customer_id": "erased-x", "state": "OPEN", "amount": 5, "contact_email": nil})
	insertAudit(t, db, "orders", "I", nil,
		map[string]any{"id": "o-2", "customer_id": "cust-1", "state": "NEW", "amount": 9, "contact_email": "a@example.com"})
	insertAudit(t, db, "orders", "I", nil, map[string]any{"id": "o-3", "customer_id": "cust-2", "contact_email": "b@example.com"})
	insertAudit(t, db, "customers", "D", map[string]any{"id": "cust-1", "name": "Alice", "state": "ACTIVE"}, nil)
	insertAudit(t, db, "customers", "D", map[string]any{"id": "cust-2", "name": "Bob", "state": "ACTIVE"}, nil)
	insertAudit(t, db, "tax_exemptions", "I", nil, map[string]any{"id": "t-1", "party_id": "cust-1", "reason": "personal"})
	insertAudit(t, db, "unlisted", "I", nil, map[string]any{"customer_id": "cust-1", "secret": "x", "id": 7})
	insertAudit(t, db, "unlisted", "I", nil, map[string]any{"owner": "cust-1"}) // not under a configured key: not found

	var n int
	require.NoError(t, app.QueryRow(erasure.AuditRedactSQL, "cust-1", "erased-0001").Scan(&n))
	assert.Equal(t, 5, n)

	row := func(table string, field string, id string) map[string]any {
		var raw sql.NullString
		require.NoError(t, db.QueryRow(`SELECT `+field+`::text FROM audit.logged_actions WHERE table_name = $1 AND (`+field+`->>'id' = $2 OR `+field+`->>'customer_id' = $2 OR `+field+`->>'party_id' = $2) LIMIT 1`, table, id).Scan(&raw))
		if !raw.Valid {
			return nil
		}
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw.String), &m))
		return m
	}
	assert.Equal(t, map[string]any{"id": "o-1", "customer_id": "erased-0001", "state": "OPEN", "amount": float64(5), "redacted": true},
		row("orders", "original_data", "o-1"), "whitelisted keys stay, personal ones go, the subject becomes the tombstone")
	assert.Equal(t, map[string]any{"id": "o-1", "customer_id": "erased-x", "state": "OPEN", "amount": float64(5), "redacted": true},
		row("orders", "new_data", "o-1"), "an already tombstoned row stays as it is, projected")
	assert.Equal(t, map[string]any{"id": "o-2", "customer_id": "erased-0001", "state": "NEW", "amount": float64(9), "redacted": true},
		row("orders", "new_data", "o-2"))
	assert.Equal(t, map[string]any{"id": "o-3", "customer_id": "cust-2", "contact_email": "b@example.com"}, row("orders", "new_data", "o-3"), "another customer is untouched")
	assert.Equal(t, map[string]any{"id": "erased-0001", "state": "ACTIVE", "redacted": true}, row("customers", "original_data", "erased-0001"),
		"customers are found by id and keep the id as the tombstone")
	assert.Equal(t, map[string]any{"id": "cust-2", "name": "Bob", "state": "ACTIVE"}, row("customers", "original_data", "cust-2"))
	assert.Equal(t, map[string]any{"party_id": "erased-0001", "redacted": true}, row("tax_exemptions", "new_data", "erased-0001"),
		"a table dropped since is matched by its name and keys")
	assert.Equal(t, map[string]any{"customer_id": "erased-0001", "redacted": true}, row("unlisted", "new_data", "erased-0001"),
		"a table nobody listed is matched by customer_id and keeps nothing")

	// The trail of who and when stays; the statement text goes.
	assert.Equal(t, 5, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE query IS NULL`))
	assert.Equal(t, 8, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = 'alice' AND transaction_id = 42 AND schema_name = 'public' AND action_tstamp_clk IS NOT NULL`))
	assert.Equal(t, 3, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE query IS NOT NULL`))
	assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE original_data::text LIKE '%Alice%' OR new_data::text LIKE '%a@example.com%'`))

	// Idempotent: nothing matches the subject any more.
	require.NoError(t, app.QueryRow(erasure.AuditRedactSQL, "cust-1", "erased-0002").Scan(&n))
	assert.Zero(t, n)

	mustExec(t, db, down)
	_, err = db.Exec(`SELECT audit.redact_subject('a', 'erased-b')`)
	assert.Error(t, err)
}

func TestAuditRedactSubjectRefusesABlankSubjectAndABadTombstone(t *testing.T) {
	db, app := auditFixture(t, "audit2")
	up, _, err := erasure.AuditRedactMigration(erasure.AuditRedactConfig{AppRole: "audit2_app"})
	require.NoError(t, err)
	mustExec(t, db, up)
	insertAudit(t, db, "orders", "I", nil, map[string]any{"customer_id": "c", "id": "1"})

	_, err = app.Exec(erasure.AuditRedactSQL, "", "erased-1")
	assert.ErrorContains(t, err, "subject id is blank")
	_, err = app.Exec(erasure.AuditRedactSQL, "c", "not-a-tombstone")
	assert.ErrorContains(t, err, "must start with erased-")
	assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data ? 'redacted'`), "nothing was redacted")
}

// The redaction runs after the data change in the erase transaction, on rows the real trigger wrote.

func TestAuditRedactAfterTheDataChangeCoversTheTriggerRows(t *testing.T) {
	db, app := auditFixture(t, "audit3")
	up, _, err := erasure.AuditRedactMigration(auditConfig("audit3_app"))
	require.NoError(t, err)
	mustExec(t, db, up)

	mustExec(t, app, `INSERT INTO orders VALUES ('o-1', 'cust-1', 'OPEN', 5, 'a@example.com')`)
	tx, err := app.Begin()
	require.NoError(t, err)
	mustExec(t, tx, `UPDATE orders SET customer_id = 'erased-7', contact_email = NULL WHERE customer_id = 'cust-1'`)
	var n int
	require.NoError(t, tx.QueryRow(erasure.AuditRedactSQL, "cust-1", "erased-7").Scan(&n))
	require.NoError(t, tx.Commit())
	assert.Equal(t, 2, n, "the insert row and the update's old row")

	assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE original_data::text LIKE '%cust-1%' OR new_data::text LIKE '%cust-1%' OR original_data::text LIKE '%example.com%' OR new_data::text LIKE '%example.com%'`))
	assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'orders' AND (new_data->>'redacted' = 'true' OR original_data->>'redacted' = 'true')`))
}

// A customer's own writes carry the customer's id as user_name (a self-service call): the erase
// rewrites it to the tombstone on an exact match, and keeps every staff, admin and system name.

func TestAuditRedactSubjectPseudonymisesTheCustomersOwnUserName(t *testing.T) {
	db, app := auditFixture(t, "audit4")
	cfg := auditConfig("audit4_app")
	cfg.PseudonymiseActor = true
	up, _, err := erasure.AuditRedactMigration(cfg)
	require.NoError(t, err)
	mustExec(t, db, up)

	// Written by the real trigger, as the customer, as staff and as the system.
	for _, w := range []struct{ user, id, customer string }{
		{"cust-1", "o-1", "cust-1"}, {"staff.bob", "o-2", "cust-1"}, {"system.order-management", "o-3", "cust-1"},
		{"cust-1", "o-4", "cust-2"}, // the customer's id, on another customer's row: only the name goes
		{"CUST-1", "o-5", "cust-2"}, {"cust-10", "o-6", "cust-2"}, {"cust-", "o-7", "cust-2"}, {"cust-1 ", "o-8", "cust-2"},
		{"admin", "o-9", "cust-2"}, {"cust%", "o-10", "cust-2"},
	} {
		tx, err := app.Begin()
		require.NoError(t, err)
		mustExec(t, tx, `SELECT set_config('app.current_user', $1, true)`, w.user)
		mustExec(t, tx, `INSERT INTO orders VALUES ($1, $2, 'OPEN', 1, 'x@example.com')`, w.id, w.customer)
		require.NoError(t, tx.Commit())
	}
	users := func(id string) string {
		var u string
		require.NoError(t, db.QueryRow(`SELECT user_name FROM audit.logged_actions WHERE new_data->>'id' = $1`, id).Scan(&u))
		return u
	}

	var n int
	require.NoError(t, app.QueryRow(erasure.AuditRedactSQL, "cust-1", "erased-0001").Scan(&n))
	assert.Equal(t, 4, n, "o-1 and o-2 and o-3 by data, o-4 by user_name")

	assert.Equal(t, "erased-0001", users("o-1"), "the customer's own write")
	assert.Equal(t, "staff.bob", users("o-2"), "staff on the customer's row stays")
	assert.Equal(t, "system.order-management", users("o-3"), "the system stays")
	assert.Equal(t, "erased-0001", users("o-4"), "the customer's id as the actor is rewritten wherever it is")
	for id, want := range map[string]string{"o-5": "CUST-1", "o-6": "cust-10", "o-7": "cust-", "o-8": "cust-1 ", "o-9": "admin", "o-10": "cust%"} {
		assert.Equal(t, want, users(id), "an inexact match is kept: "+id)
	}
	assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = 'cust-1'`))

	// o-4 is another customer's row: its data stays, only the actor name and the statement go.
	var email sql.NullString
	var query sql.NullString
	require.NoError(t, db.QueryRow(`SELECT new_data->>'contact_email', query FROM audit.logged_actions WHERE new_data->>'id' = 'o-4'`).Scan(&email, &query))
	assert.Equal(t, "x@example.com", email.String)
	assert.False(t, query.Valid, "the statement text carries the customer's data and goes")
	assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data->>'id' = 'o-4' AND new_data ? 'redacted'`), "another customer's data is not projected")
}

// ---- audit redaction lookup indexes --------------------------------------------------------------

// applyIndexed creates the indexes of AuditRedactIndexMigrations, one file each as a service would,
// then the function rendered with IndexedLookup.
func applyIndexed(t *testing.T, db *sql.DB, cfg erasure.AuditRedactConfig) []erasure.AuditIndexMigration {
	t.Helper()
	cfg.IndexedLookup = false
	first, _, err := erasure.AuditRedactMigration(cfg)
	require.NoError(t, err)
	mustExec(t, db, first)
	ms, err := erasure.AuditRedactIndexMigrations(cfg)
	require.NoError(t, err)
	for _, m := range ms {
		mustExec(t, db, m.Up)
		mustExec(t, db, m.Up) // IF NOT EXISTS: a rerun is harmless
	}
	cfg.IndexedLookup = true
	second, _, err := erasure.AuditRedactMigration(cfg)
	require.NoError(t, err)
	mustExec(t, db, second)
	return ms
}

func TestAuditRedactIndexesCreateAndDropConcurrently(t *testing.T) {
	db, _ := auditFixture(t, "auditidx1")
	cfg := auditConfig("auditidx1_app")
	cfg.PseudonymiseActor = true
	ms := applyIndexed(t, db, cfg)
	indexes := func() int {
		return count(t, db, `SELECT count(*) FROM pg_indexes WHERE schemaname = 'audit' AND tablename = 'logged_actions' AND indexname LIKE 'audit_redact_%'`)
	}
	assert.Equal(t, len(ms), indexes())
	assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid WHERE c.relname LIKE 'audit_redact_%' AND NOT i.indisvalid`))
	for _, m := range ms {
		mustExec(t, db, m.Down)
		mustExec(t, db, m.Down) // IF EXISTS
	}
	assert.Zero(t, indexes())
}

// seedAuditRows writes n audit rows for about n/20 customers, the way the trigger would, in bulk.
func seedAuditRows(t *testing.T, db *sql.DB, n int) {
	t.Helper()
	mustExec(t, db, `INSERT INTO audit.logged_actions (schema_name, table_name, user_name, transaction_id, action, original_data, new_data, query)
		SELECT 'public', 'orders', 'staff.' || (g % 7), g, CASE WHEN g % 2 = 0 THEN 'U' ELSE 'I' END,
		       CASE WHEN g % 2 = 0 THEN jsonb_build_object('id', 'o-' || g, 'customer_id', 'cust-' || (g % ($1::int / 20)), 'state', 'OPEN') END,
		       jsonb_build_object('id', 'o-' || g, 'customer_id', 'cust-' || (g % ($1::int / 20)), 'state', 'NEW', 'contact_email', 'x' || g || '@example.com'),
		       'UPDATE orders ...'
		FROM generate_series(1, $1::int) AS g`, n)
	mustExec(t, db, `ANALYZE audit.logged_actions`)
}

// The query-plan test: with enough rows for the planner to care, the candidate query of the indexed
// function is a BitmapOr of the expression indexes (no sequential scan of the audit table), and running
// the function itself reads the table through them: the statistics views count no sequential scan.
func TestAuditRedactSubjectFindsItsRowsThroughTheIndexes(t *testing.T) {
	db, app := auditFixture(t, "auditidx2")
	cfg := auditConfig("auditidx2_app")
	cfg.PseudonymiseActor = true
	applyIndexed(t, db, cfg)
	seedAuditRows(t, db, 200000)
	mustExec(t, db, `INSERT INTO audit.logged_actions (schema_name, table_name, user_name, transaction_id, action, new_data)
		VALUES ('public', 'orders', 'cust-42', 1, 'I', '{"id": "o-x", "customer_id": "cust-other"}')`)

	probe, err := erasure.AuditRedactProbeSQL(cfg)
	require.NoError(t, err)
	var planJSON string
	require.NoError(t, db.QueryRow(`EXPLAIN (FORMAT JSON) `+strings.ReplaceAll(probe, "$1", "'cust-42'")).Scan(&planJSON))
	var plan []struct{ Plan map[string]any }
	require.NoError(t, json.Unmarshal([]byte(planJSON), &plan))
	var nodes []map[string]any
	var walk func(n map[string]any)
	walk = func(n map[string]any) {
		nodes = append(nodes, n)
		kids, _ := n["Plans"].([]any)
		for _, k := range kids {
			walk(k.(map[string]any))
		}
	}
	walk(plan[0].Plan)
	types := map[string]int{}
	used := map[string]bool{}
	for _, n := range nodes {
		types[n["Node Type"].(string)]++
		if name, ok := n["Index Name"].(string); ok {
			used[name] = true
		}
	}
	assert.Zero(t, types["Seq Scan"], "the audit table is not read in full: %s", planJSON)
	assert.Equal(t, 1, types["BitmapOr"], planJSON)
	for _, name := range []string{"audit_redact_original_customer_id", "audit_redact_new_customer_id", "audit_redact_user_name"} {
		assert.True(t, used[name], "the plan uses %s: %s", name, planJSON)
	}

	// The function itself: no sequential scan is counted. The statistics are flushed by the
	// session a moment after it goes idle, so wait for the index scans to show.
	stat := func() (seq, idx int) {
		require.NoError(t, db.QueryRow(`SELECT coalesce(sum(seq_scan), 0)::int FROM pg_stat_all_tables WHERE relid = 'audit.logged_actions'::regclass`).Scan(&seq))
		require.NoError(t, db.QueryRow(`SELECT coalesce(sum(idx_scan), 0)::int FROM pg_stat_all_indexes WHERE relid = 'audit.logged_actions'::regclass`).Scan(&idx))
		return seq, idx
	}
	time.Sleep(2 * time.Second)
	seq0, idx0 := stat()
	var n int
	require.NoError(t, app.QueryRow(erasure.AuditRedactSQL, "cust-42", "erased-0042").Scan(&n))
	assert.Equal(t, 21, n, "20 rows carry the customer id, one carries it as the actor")

	var seq1, idx1 int
	require.Eventually(t, func() bool { seq1, idx1 = stat(); return idx1 > idx0 }, 15*time.Second, 500*time.Millisecond,
		"the function read the audit table through an index")
	assert.Equal(t, seq0, seq1, "the function made no sequential scan of the audit table")
	assert.Equal(t, 21, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data->>'customer_id' = 'erased-0042' OR user_name = 'erased-0042'`))
}

// The indexed function finds and rewrites exactly what the scanning one does: the same fixtures in two
// databases, one with each rendering, end in the same rows.
func TestIndexedRedactSubjectEqualsTheScanningOne(t *testing.T) {
	for name, actor := range map[string]bool{"auditidx3": false, "auditidx4": true} {
		t.Run(name, func(t *testing.T) {
			cfg := auditConfig(name + "_app")
			cfg.PseudonymiseActor = actor
			plainDB, plainApp := auditFixture(t, name+"p")
			plainCfg := cfg
			plainCfg.AppRole = name + "p_app"
			up, _, err := erasure.AuditRedactMigration(plainCfg)
			require.NoError(t, err)
			mustExec(t, plainDB, up)
			idxDB, idxApp := auditFixture(t, name+"i")
			cfg.AppRole = name + "i_app"
			applyIndexed(t, idxDB, cfg)

			dump := func(db *sql.DB) []string {
				rows, err := db.Query(`SELECT table_name || '|' || coalesce(user_name, '') || '|' || coalesce(original_data::text, '-') || '|' || coalesce(new_data::text, '-') || '|' || coalesce(query, '-')
				                       FROM audit.logged_actions ORDER BY action_tstamp_clk, transaction_id`)
				require.NoError(t, err)
				defer func() { _ = rows.Close() }()
				var out []string
				for rows.Next() {
					var l string
					require.NoError(t, rows.Scan(&l))
					out = append(out, l)
				}
				return out
			}
			for _, db := range []*sql.DB{plainDB, idxDB} {
				insertAudit(t, db, "orders", "U", map[string]any{"id": "o-1", "customer_id": "cust-1", "state": "OPEN", "contact_email": "a@example.com"},
					map[string]any{"id": "o-1", "customer_id": "cust-1", "state": "SHIPPED"})
				insertAudit(t, db, "orders", "I", nil, map[string]any{"id": "o-2", "customer_id": "cust-2", "contact_email": "b@example.com"})
				insertAudit(t, db, "customers", "D", map[string]any{"id": "cust-1", "name": "Alice", "state": "ACTIVE"}, nil)
				insertAudit(t, db, "customers", "D", map[string]any{"id": "cust-2", "name": "Bob", "state": "ACTIVE"}, nil)
				insertAudit(t, db, "tax_exemptions", "I", nil, map[string]any{"id": "t-1", "party_id": "cust-1"})
				insertAudit(t, db, "unlisted", "I", nil, map[string]any{"customer_id": "cust-1", "id": 7})
				insertAudit(t, db, "unlisted", "I", nil, map[string]any{"owner": "cust-1"})
				insertAudit(t, db, "orders", "I", nil, map[string]any{"id": "cust-1", "customer_id": "cust-2"}) // the id key is not one of orders' keys
				mustExec(t, db, `INSERT INTO audit.logged_actions (schema_name, table_name, user_name, transaction_id, action, new_data, query)
				                 VALUES ('public', 'orders', 'cust-1', 43, 'I', '{"id": "o-9", "customer_id": "cust-2"}', 'q')`)
			}
			var a, b int
			require.NoError(t, plainApp.QueryRow(erasure.AuditRedactSQL, "cust-1", "erased-0001").Scan(&a))
			require.NoError(t, idxApp.QueryRow(erasure.AuditRedactSQL, "cust-1", "erased-0001").Scan(&b))
			assert.Equal(t, a, b)
			assert.Positive(t, a)
			assert.Equal(t, dump(plainDB), dump(idxDB))
		})
	}
}

// ---- outbox status and scrub -------------------------------------------------------------------

func outboxFixture(t *testing.T, name string) *sql.DB {
	t.Helper()
	return outboxFixtureWith(t, name, `status VARCHAR(50) NOT NULL DEFAULT 'PENDING'`)
}

// outboxFixtureWith creates customer-management's outbox shape (migrations 000009 and 000010) with
// statusDDL as the definition of the status column (and any constraint after it).
func outboxFixtureWith(t *testing.T, name, statusDDL string) *sql.DB {
	t.Helper()
	db := freshDB(t, name)
	mustExec(t, db, `CREATE TABLE outbox_events (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(), payload JSONB NOT NULL,
		`+statusDDL+`, created_at TIMESTAMPTZ DEFAULT NOW(),
		processed_at TIMESTAMPTZ, routing_key VARCHAR(255) NOT NULL, headers JSONB)`)
	return db
}

func insertStatus(db *sql.DB, status string) error {
	_, err := db.Exec(`INSERT INTO outbox_events (payload, routing_key, status) VALUES ('{}', 'k', $1)`, status)
	return err
}

var (
	previousOutboxStatuses = []string{"PENDING", "PUBLISHED", "FAILED"}
	allOutboxStatuses      = []string{"PENDING", "PUBLISHED", "FAILED", "DEAD"}
)

func TestOutboxStatusMigrationAddsTheTerminalStatusAndRestoresThePreviousOne(t *testing.T) {
	db := outboxFixtureWith(t, "obstatus", `status VARCHAR(50) NOT NULL DEFAULT 'PENDING' CHECK (status IN ('PENDING', 'PUBLISHED', 'FAILED'))`)
	m, err := erasure.OutboxStatusMigration(erasure.OutboxStatusConfig{Statuses: allOutboxStatuses, PreviousStatuses: previousOutboxStatuses})
	require.NoError(t, err)
	require.NoError(t, insertStatus(db, "FAILED"))
	assert.ErrorContains(t, insertStatus(db, "DEAD"), "outbox_events_status_check", "the old constraint rejects DEAD")

	mustExec(t, db, m.Up)
	mustExec(t, db, m.Up) // re-runnable
	mustExec(t, db, m.Validate)
	mustExec(t, db, m.Validate)
	mustExec(t, db, m.ValidateDown)
	require.NoError(t, insertStatus(db, "DEAD"))
	assert.ErrorContains(t, insertStatus(db, "BOGUS"), "outbox_events_status_check")
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM pg_constraint WHERE conrelid = 'outbox_events'::regclass AND contype = 'c' AND convalidated`))

	// Down cannot restore the list while a DEAD row exists: it fails loudly, the table is unchanged.
	_, err = db.Exec(m.Down)
	assert.ErrorContains(t, err, "violated by some row")
	require.NoError(t, insertStatus(db, "PUBLISHED"), "the failed down changed nothing")
	mustExec(t, db, `DELETE FROM outbox_events WHERE status = 'DEAD'`)

	mustExec(t, db, m.Down)
	assert.ErrorContains(t, insertStatus(db, "DEAD"), "outbox_events_status_check", "the previous list is back")
	assert.ErrorContains(t, insertStatus(db, "BOGUS"), "outbox_events_status_check", "the previous constraint, not none")
	require.NoError(t, insertStatus(db, "PENDING"))
	mustExec(t, db, m.Down) // re-runnable
}

func TestOutboxStatusMigrationHandlesANonDefaultConstraintName(t *testing.T) {
	ddl := `status VARCHAR(50) NOT NULL DEFAULT 'PENDING', CONSTRAINT chk_outbox_state CHECK (status IN ('PENDING', 'PUBLISHED', 'FAILED'))`

	// Without the name the old constraint survives and still rejects DEAD: the name is required.
	db := outboxFixtureWith(t, "obstatusname1", ddl)
	m, err := erasure.OutboxStatusMigration(erasure.OutboxStatusConfig{Statuses: allOutboxStatuses, PreviousStatuses: previousOutboxStatuses})
	require.NoError(t, err)
	mustExec(t, db, m.Up)
	assert.ErrorContains(t, insertStatus(db, "DEAD"), "chk_outbox_state")

	db = outboxFixtureWith(t, "obstatusname2", ddl)
	m, err = erasure.OutboxStatusMigration(erasure.OutboxStatusConfig{
		Statuses: allOutboxStatuses, PreviousStatuses: previousOutboxStatuses, ExistingConstraint: "chk_outbox_state",
	})
	require.NoError(t, err)
	mustExec(t, db, m.Up)
	mustExec(t, db, m.Validate)
	require.NoError(t, insertStatus(db, "DEAD"))
	assert.ErrorContains(t, insertStatus(db, "BOGUS"), "outbox_events_status_check")
	mustExec(t, db, `DELETE FROM outbox_events WHERE status = 'DEAD'`)

	mustExec(t, db, m.Down)
	assert.ErrorContains(t, insertStatus(db, "DEAD"), "chk_outbox_state", "the service's own constraint name is back")
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM pg_constraint WHERE conrelid = 'outbox_events'::regclass AND contype = 'c'`))
}

func TestOutboxStatusMigrationValidatesInASeparateStepAndFailsLoudly(t *testing.T) {
	db := outboxFixture(t, "obstatus2")
	mustExec(t, db, `INSERT INTO outbox_events (payload, routing_key, status) VALUES ('{}', 'k', 'PROCESSING')`)
	m, err := erasure.OutboxStatusMigration(erasure.OutboxStatusConfig{Statuses: []string{"PENDING", "DEAD"}, PreviousStatuses: []string{"PENDING"}})
	require.NoError(t, err)

	// Up scans nothing: it succeeds although an old row violates the list, and new rows are checked at once.
	mustExec(t, db, m.Up)
	assert.ErrorContains(t, insertStatus(db, "BOGUS"), "outbox_events_status_check")
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM pg_constraint WHERE conrelid = 'outbox_events'::regclass AND contype = 'c' AND NOT convalidated`))

	_, err = db.Exec(m.Validate)
	assert.ErrorContains(t, err, "violated by some row")
}

func scrubConfig() erasure.OutboxScrubConfig {
	return erasure.OutboxScrubConfig{
		Match: `payload->>'id' = $1 OR payload->>'customer_id' = $1`,
		Keep:  `routing_key = 'evt.customer.deleted'`,
	}
}

func TestOutboxScrubStatement(t *testing.T) {
	db := outboxFixture(t, "obscrub")
	status, err := erasure.OutboxStatusMigration(erasure.OutboxStatusConfig{Statuses: allOutboxStatuses, PreviousStatuses: previousOutboxStatuses})
	require.NoError(t, err)
	mustExec(t, db, status.Up)
	mustExec(t, db, status.Validate)

	seed := func(status, key, payload, age string) {
		mustExec(t, db, `INSERT INTO outbox_events (payload, routing_key, status, created_at) VALUES ($1::jsonb, $2, $3, now() - $4::interval)`, payload, key, status, age)
	}
	mine := `{"id": "cust-1", "name": "Alice"}`
	seed("PENDING", "evt.customer.updated", mine, "1 hour")
	seed("FAILED", "evt.customer.updated", mine, "1 hour")
	seed("DEAD", "evt.customer.updated", mine, "1 hour")
	seed("PUBLISHED", "evt.customer.updated", mine, "1 hour")                   // younger than the retention
	seed("PUBLISHED", "evt.customer.updated", mine, "30 days")                  // already past it: the pruner takes it
	seed("PENDING", "evt.order.created", `{"customer_id": "cust-1"}`, "1 hour") // named by a second key
	seed("PENDING", "evt.customer.updated", `{"id": "cust-2"}`, "1 hour")       // another customer
	seed("PENDING", "evt.customer.deleted", `{"id": "cust-1"}`, "1 hour")       // never scrubbed

	stmt, err := erasure.OutboxScrubStatement(scrubConfig())
	require.NoError(t, err)
	res, err := db.Exec(stmt, "cust-1", erasure.IntervalArg(7*24*time.Hour))
	require.NoError(t, err)
	affected, _ := res.RowsAffected()
	assert.EqualValues(t, 5, affected)

	q := func(where string) int {
		return count(t, db, `SELECT count(*) FROM outbox_events WHERE `+where)
	}
	assert.Equal(t, 1, q(`payload::text LIKE '%Alice%' OR payload->>'customer_id' = 'cust-1'`), "no personal payload is left but the one row past the retention")
	assert.Equal(t, 5, q(`payload = '{"redacted": true}'::jsonb`))
	assert.Equal(t, 4, q(`status = 'DEAD'`), "the relayable rows and the DEAD one end DEAD")
	assert.Equal(t, 1, q(`status = 'PUBLISHED' AND payload = '{"redacted": true}'::jsonb`), "a recent PUBLISHED row keeps its status")
	assert.Equal(t, 1, q(`status = 'PUBLISHED' AND payload->>'name' = 'Alice'`), "a row past the retention is left to the pruner")
	assert.Equal(t, 1, q(`routing_key = 'evt.customer.deleted' AND payload->>'id' = 'cust-1' AND status = 'PENDING'`), "the deletion event itself is kept")
	assert.Equal(t, 1, q(`payload->>'id' = 'cust-2' AND status = 'PENDING'`))

	// The relay selects only what it retries: nothing scrubbed is ever published.
	assert.Equal(t, 2, q(`status IN ('PENDING', 'FAILED')`), "only cust-2's row and the deletion event are left to relay")

	// A rerun changes nothing.
	res, err = db.Exec(stmt, "cust-1", erasure.IntervalArg(7*24*time.Hour))
	require.NoError(t, err)
	affected, _ = res.RowsAffected()
	assert.Zero(t, affected)
}
