package repository_test

import (
	"net/url"
	"os"
	"strings"
	"testing"

	"tmf/pkg/erasure"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func openGorm(t *testing.T, url string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(gormPostgres.Open(url), &gorm.Config{})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

// freshDBURL creates an empty database next to the shared test one, so a migration test can walk
// the version up and down without disturbing the other tests' schema.
func freshDBURL(t *testing.T, name string) string {
	t.Helper()
	base := strings.TrimSpace(dbURL)
	admin := openGorm(t, base)
	require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
	// Registered before the caller's own cleanups, so it runs after they have closed their
	// migrate instance and connections (t.Cleanup is LIFO); FORCE covers any straggler.
	t.Cleanup(func() { _ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)").Error })

	u, err := url.Parse(base)
	require.NoError(t, err)
	u.Path = "/" + name
	return u.String()
}

// TestMigration000004_DownThenUpRoundTrip: the published-outbox index is dropped by the down
// migration, recreated by the up migration, and nothing else changes on the way.
func TestMigration000004_DownThenUpRoundTrip(t *testing.T) {
	url := freshDBURL(t, "migration_roundtrip")
	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })

	db := openGorm(t, url)
	indexDef := func() string {
		var def string
		require.NoError(t, db.Raw(`SELECT indexdef FROM pg_indexes WHERE indexname = 'idx_outbox_published'`).Scan(&def).Error)
		return def
	}
	version := func() uint {
		v, dirty, err := m.Version()
		require.NoError(t, err)
		require.False(t, dirty)
		return v
	}

	require.NoError(t, m.Up())
	require.EqualValues(t, 13, version())
	require.NoError(t, m.Steps(-9), "000013 to 000005 down")
	require.EqualValues(t, 4, version())
	want := indexDef()
	assert.Contains(t, want, "(created_at)")

	require.NoError(t, m.Steps(-1), "000004 down")
	assert.EqualValues(t, 3, version())
	assert.Empty(t, indexDef(), "the down migration drops the index")

	require.NoError(t, m.Steps(1), "000004 up again")
	assert.EqualValues(t, 4, version())
	assert.Equal(t, want, indexDef(), "the up migration recreates the same index")
}

// TestMigration000005_DownThenUpRoundTrip: the fulfilment columns are added by the up migration and
// dropped by the down one, which leaves the stored orders as they were.
func TestMigration000005_DownThenUpRoundTrip(t *testing.T) {
	url := freshDBURL(t, "migration_fulfilment")
	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	db := openGorm(t, url)
	columns := func() []string {
		var cols []string
		require.NoError(t, db.Raw(`SELECT column_name FROM information_schema.columns WHERE table_name = 'product_orders' AND column_name LIKE 'fulfilment_%' ORDER BY 1`).Scan(&cols).Error)
		return cols
	}

	require.NoError(t, m.Migrate(4))
	assert.Empty(t, columns())
	require.NoError(t, db.Exec(`INSERT INTO product_orders (id, saga_id, cart_id, customer_id, state, cart, created_at, updated_at)
		VALUES (gen_random_uuid(), gen_random_uuid(), 'c', 'u', 'acknowledged', '{}', now(), now())`).Error)

	require.NoError(t, m.Steps(1), "000005 up")
	assert.Equal(t, []string{"fulfilment_at", "fulfilment_reason", "fulfilment_service_order_id", "fulfilment_state"}, columns())
	var withFulfilment int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM product_orders WHERE fulfilment_state IS NOT NULL`).Scan(&withFulfilment).Error)
	assert.Zero(t, withFulfilment, "an existing order has no fulfilment")

	require.NoError(t, m.Steps(-1), "000005 down")
	assert.Empty(t, columns())
	var orders int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM product_orders`).Scan(&orders).Error)
	assert.EqualValues(t, 1, orders)
}

// TestMigration000006_DownThenUpRoundTrip: the installation columns are added by the up migration and
// dropped by the down one, which leaves the stored orders as they were.
func TestMigration000006_DownThenUpRoundTrip(t *testing.T) {
	url := freshDBURL(t, "migration_installation")
	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	db := openGorm(t, url)
	columns := func() []string {
		var cols []string
		require.NoError(t, db.Raw(`SELECT column_name FROM information_schema.columns WHERE table_name = 'product_orders' AND column_name LIKE 'installation_%' ORDER BY 1`).Scan(&cols).Error)
		return cols
	}

	require.NoError(t, m.Migrate(5))
	assert.Empty(t, columns())
	require.NoError(t, db.Exec(`INSERT INTO product_orders (id, saga_id, cart_id, customer_id, state, cart, created_at, updated_at)
		VALUES (gen_random_uuid(), gen_random_uuid(), 'c', 'u', 'acknowledged', '{}', now(), now())`).Error)

	require.NoError(t, m.Steps(1), "000006 up")
	assert.Equal(t, []string{"installation_completed_at", "installation_work_order_id"}, columns())
	var installed int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM product_orders WHERE installation_work_order_id IS NOT NULL`).Scan(&installed).Error)
	assert.Zero(t, installed, "an existing order has no installation")

	require.NoError(t, m.Steps(-1), "000006 down")
	assert.Empty(t, columns())
	var orders int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM product_orders`).Scan(&orders).Error)
	assert.EqualValues(t, 1, orders)
}

// TestMigration000007_DownThenUpRoundTrip: the order kind and the termination claims are added by the
// up migration and dropped by the down one, which leaves the stored orders as they were (purchases).
func TestMigration000007_DownThenUpRoundTrip(t *testing.T) {
	url := freshDBURL(t, "migration_termination")
	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	db := openGorm(t, url)
	exists := func(table string) bool {
		var n int64
		require.NoError(t, db.Raw(`SELECT count(*) FROM information_schema.tables WHERE table_name = ?`, table).Scan(&n).Error)
		return n > 0
	}

	require.NoError(t, m.Migrate(6))
	require.NoError(t, db.Exec(`INSERT INTO product_orders (id, saga_id, cart_id, customer_id, state, cart, created_at, updated_at)
		VALUES (gen_random_uuid(), gen_random_uuid(), 'c', 'u', 'acknowledged', '{}', now(), now())`).Error)
	assert.False(t, exists("product_terminations"))

	require.NoError(t, m.Steps(1), "000007 up")
	assert.True(t, exists("product_terminations"))
	var kind string
	require.NoError(t, db.Raw(`SELECT kind FROM product_orders`).Scan(&kind).Error)
	assert.Equal(t, "purchase", kind, "an existing order is a purchase")
	assert.Error(t, db.Exec(`UPDATE product_orders SET kind = 'bogus'`).Error, "the kind is constrained")

	require.NoError(t, m.Steps(-1), "000007 down")
	assert.False(t, exists("product_terminations"))
	var orders int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM product_orders`).Scan(&orders).Error)
	assert.EqualValues(t, 1, orders)
}

// The erasure migrations are the kit's templates, rendered once and committed: a template change in
// pkg/erasure that is not regenerated here would leave this service on the old SQL.
func TestErasureMigrations_AreTheKitsTemplatesRendered(t *testing.T) {
	dir := "../../../internal/infrastructure/postgres/migrations/"
	read := func(name string) string {
		b, err := os.ReadFile(dir + name)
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

// auditRedactConfig is what this service decides about the audit redaction: what a redacted
// product_orders row keeps. 000009 renders it as is; 000010 renders it with the opt-in.
func auditRedactConfig() erasure.AuditRedactConfig {
	return erasure.AuditRedactConfig{
		AppRole: "current_user",
		Tables: []erasure.AuditTable{{Name: "product_orders", Keep: []string{
			"id", "saga_id", "cart_id", "state", "kind", "created_at", "updated_at",
			"fulfilment_service_order_id", "fulfilment_state", "fulfilment_at",
			"installation_work_order_id", "installation_completed_at"}}},
	}
}

// 000010 re-creates audit.redact_subject with PseudonymiseActor (PERSONAL_DATA.md 4.8): the same
// whitelist, rendered with the opt-in, as a new migration because 000009 is applied. Its down
// restores the body 000009 created, so it is 000009's up.
func TestErasureMigration000010_IsTheKitsTemplateWithTheOptIn(t *testing.T) {
	dir := "../../../internal/infrastructure/postgres/migrations/"
	read := func(name string) string {
		b, err := os.ReadFile(dir + name)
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

// The outbox status column has no CHECK constraint, so the terminal status the scrub writes (DEAD)
// needs no status migration (erasure.OutboxStatusMigration is for services that constrain it).
func TestOutboxStatus_IsUnconstrainedSoDeadNeedsNoMigration(t *testing.T) {
	db := setupDB(t)
	var n int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM pg_constraint c JOIN pg_class r ON r.oid = c.conrelid
		WHERE r.relname = 'outbox_events' AND c.contype = 'c'`).Scan(&n).Error)
	assert.Zero(t, n)
	require.NoError(t, db.Exec(`INSERT INTO outbox_events (id, topic, payload, status) VALUES (gen_random_uuid(), 't', '{}', ?)`, erasure.TerminalOutboxStatus).Error)
}

// 000008, 000009 and 000010 go up and down: the ledger table and the redaction functions come and go
// (000010 down restores 000009's body), and the audit schema the order table's trigger writes to stays.
func TestMigrations000008To000010_DownThenUpRoundTrip(t *testing.T) {
	url := freshDBURL(t, "migration_erasure")
	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	db := openGorm(t, url)
	count := func(q string) int64 {
		var n int64
		require.NoError(t, db.Raw(q).Scan(&n).Error)
		return n
	}
	ledger := func() int64 {
		return count(`SELECT count(*) FROM information_schema.tables WHERE table_name = 'erased_customers'`)
	}
	redact := func() int64 {
		return count(`SELECT count(*) FROM pg_proc WHERE proname IN ('redact_subject', 'redact_row')`)
	}
	pseudonymises := func() bool {
		return count(`SELECT count(*) FROM pg_proc WHERE proname = 'redact_subject' AND prosrc LIKE '%user_name     = CASE%'`) == 1
	}

	require.NoError(t, m.Migrate(10))
	assert.EqualValues(t, 1, ledger())
	assert.EqualValues(t, 2, redact())
	assert.True(t, pseudonymises())

	require.NoError(t, m.Steps(-1), "000010 down")
	assert.EqualValues(t, 2, redact(), "the functions of 000009 are back")
	assert.False(t, pseudonymises())

	require.NoError(t, m.Steps(-2), "000009 and 000008 down")
	assert.Zero(t, ledger())
	assert.Zero(t, redact())
	assert.EqualValues(t, 1, count(`SELECT count(*) FROM information_schema.tables WHERE table_schema = 'audit' AND table_name = 'logged_actions'`))

	require.NoError(t, m.Steps(3), "all up again")
	assert.EqualValues(t, 1, ledger())
	assert.EqualValues(t, 2, redact())
	assert.True(t, pseudonymises())
}

// TestMigration000011_DownThenUpRoundTrip: the nothing-to-fulfil flag is added by the up migration
// (false for every stored order) and dropped by the down one, which leaves the orders as they were.
func TestMigration000011_DownThenUpRoundTrip(t *testing.T) {
	url := freshDBURL(t, "migration_nothing_to_fulfil")
	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	db := openGorm(t, url)
	columns := func() []string {
		var cols []string
		require.NoError(t, db.Raw(`SELECT column_name FROM information_schema.columns WHERE table_name = 'product_orders' AND column_name = 'fulfilment_nothing_to_fulfil'`).Scan(&cols).Error)
		return cols
	}

	require.NoError(t, m.Migrate(10))
	assert.Empty(t, columns())
	require.NoError(t, db.Exec(`INSERT INTO product_orders (id, saga_id, cart_id, customer_id, state, cart, created_at, updated_at)
		VALUES (gen_random_uuid(), gen_random_uuid(), 'c', 'u', 'acknowledged', '{}', now(), now())`).Error)

	require.NoError(t, m.Steps(1), "000011 up")
	assert.Equal(t, []string{"fulfilment_nothing_to_fulfil"}, columns())
	var flagged int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM product_orders WHERE fulfilment_nothing_to_fulfil`).Scan(&flagged).Error)
	assert.Zero(t, flagged, "an existing order has something to fulfil")

	require.NoError(t, m.Steps(-1), "000011 down")
	assert.Empty(t, columns())
	var orders int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM product_orders`).Scan(&orders).Error)
	assert.EqualValues(t, 1, orders)
}

// TestMigration000012_DownThenUpRoundTrip: the operator-filter indexes are created by the up
// migration (with these exact definitions: a changed column list or a dropped partial predicate
// fails here) and dropped by the down one, which leaves the orders as they were.
func TestMigration000012_DownThenUpRoundTrip(t *testing.T) {
	url := freshDBURL(t, "migration_order_indexes")
	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	db := openGorm(t, url)
	indexes := func() []string {
		var names []string
		require.NoError(t, db.Raw(`SELECT indexname FROM pg_indexes WHERE tablename = 'product_orders' AND indexname LIKE 'idx_product_orders_%' ORDER BY 1`).Scan(&names).Error)
		return names
	}

	require.NoError(t, m.Migrate(11))
	assert.Equal(t, []string{"idx_product_orders_created_at"}, indexes())
	require.NoError(t, db.Exec(`INSERT INTO product_orders (id, saga_id, cart_id, customer_id, state, cart, created_at, updated_at)
		VALUES (gen_random_uuid(), gen_random_uuid(), 'c', 'u', 'acknowledged', '{}', now(), now())`).Error)

	require.NoError(t, m.Steps(1), "000012 up")
	assert.Equal(t, []string{"idx_product_orders_created_at", "idx_product_orders_fulfilment_state_created_at", "idx_product_orders_kind_created_at"}, indexes())
	assert.Equal(t, "CREATE INDEX idx_product_orders_kind_created_at ON public.product_orders USING btree (kind, created_at DESC)",
		indexDefOf(t, db, "idx_product_orders_kind_created_at"))
	assert.Equal(t, "CREATE INDEX idx_product_orders_fulfilment_state_created_at ON public.product_orders USING btree (fulfilment_state, created_at DESC) WHERE ((fulfilment_state IS NOT NULL) AND (fulfilment_state <> 'completed'::text))",
		indexDefOf(t, db, "idx_product_orders_fulfilment_state_created_at"))

	require.NoError(t, m.Steps(-1), "000012 down")
	assert.Equal(t, []string{"idx_product_orders_created_at"}, indexes())
	var orders int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM product_orders`).Scan(&orders).Error)
	assert.EqualValues(t, 1, orders)
}

func indexDefOf(t *testing.T, db *gorm.DB, name string) string {
	t.Helper()
	var def string
	require.NoError(t, db.Raw(`SELECT indexdef FROM pg_indexes WHERE indexname = ?`, name).Scan(&def).Error)
	return def
}

// TestMigration000013_DownThenUpRoundTrip: the fulfilment index's predicate admits NULL after the up
// migration and is 000012's again after the down one; the rows stay.
func TestMigration000013_DownThenUpRoundTrip(t *testing.T) {
	url := freshDBURL(t, "migration_open_index")
	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	db := openGorm(t, url)
	const name = "idx_product_orders_fulfilment_state_created_at"
	const head = "CREATE INDEX " + name + " ON public.product_orders USING btree (fulfilment_state, created_at DESC) WHERE "
	const v12 = head + "((fulfilment_state IS NOT NULL) AND (fulfilment_state <> 'completed'::text))"
	const v13 = head + "((fulfilment_state IS NULL) OR (fulfilment_state <> 'completed'::text))"

	require.NoError(t, m.Migrate(12))
	assert.Equal(t, v12, indexDefOf(t, db, name))
	require.NoError(t, db.Exec(`INSERT INTO product_orders (id, saga_id, cart_id, customer_id, state, cart, created_at, updated_at)
		VALUES (gen_random_uuid(), gen_random_uuid(), 'c', 'u', 'acknowledged', '{}', now(), now())`).Error)

	require.NoError(t, m.Steps(1), "000013 up")
	assert.Equal(t, v13, indexDefOf(t, db, name))
	require.NoError(t, m.Steps(-1), "000013 down")
	assert.Equal(t, v12, indexDefOf(t, db, name))
	require.NoError(t, m.Steps(1), "000013 up again")
	assert.Equal(t, v13, indexDefOf(t, db, name))
	var orders int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM product_orders`).Scan(&orders).Error)
	assert.EqualValues(t, 1, orders)
}

// TestOrderListIndexes_OpenFilterUsesTheFulfilmentIndex: on 200k orders of which about 30 are open
// (the steady state), the operator's fulfilmentState=open list (ListOrders' predicate and ORDER BY)
// is served by the fulfilment index, as is failed. Before 000013 open walked idx_product_orders_created_at.
func TestOrderListIndexes_OpenFilterUsesTheFulfilmentIndex(t *testing.T) {
	url := freshDBURL(t, "migration_open_explain")
	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	db := openGorm(t, url)
	require.NoError(t, m.Up())
	require.NoError(t, db.Exec(`INSERT INTO product_orders (id, saga_id, cart_id, customer_id, state, cart, created_at, updated_at, kind, fulfilment_state, fulfilment_service_order_id, fulfilment_at)
		SELECT gen_random_uuid(), gen_random_uuid(), 'c', 'u', 'acknowledged', '{}', now() - (g || ' seconds')::interval, now(),
		  CASE WHEN g % 20 = 0 THEN 'termination' ELSE 'purchase' END, fs,
		  CASE WHEN fs IS NULL THEN NULL ELSE gen_random_uuid() END, CASE WHEN fs IS NULL THEN NULL ELSE now() END
		FROM (SELECT g, CASE WHEN g % 6000 = 1 THEN 'failed' WHEN g % 6000 = 2 THEN 'acknowledged'
		  WHEN g % 6000 = 3 THEN 'inProgress' WHEN g % 6000 = 4 THEN NULL ELSE 'completed' END AS fs
		  FROM generate_series(1, 200000) g) x`).Error)
	require.NoError(t, db.Exec("ANALYZE product_orders").Error)

	for _, where := range []string{
		"(fulfilment_state IS NULL OR fulfilment_state IN ('acknowledged', 'inProgress'))",
		"fulfilment_state = 'failed'",
	} {
		var plan []string
		require.NoError(t, db.Raw("EXPLAIN SELECT * FROM product_orders WHERE "+where+" ORDER BY created_at DESC, id LIMIT 50").Scan(&plan).Error)
		assert.Contains(t, strings.Join(plan, "\n"), "idx_product_orders_fulfilment_state_created_at", where)
	}
}
