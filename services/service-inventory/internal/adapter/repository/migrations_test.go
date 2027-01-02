package repository_test

import (
	"net/url"
	"strings"
	"testing"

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
	require.NoError(t, admin.Exec("DROP DATABASE IF EXISTS "+name+" WITH (FORCE)").Error)
	require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
	// Registered before the caller's own cleanups, so it runs after they have closed their
	// migrate instance and connections (t.Cleanup is LIFO); FORCE covers any straggler.
	t.Cleanup(func() { _ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)").Error })

	u, err := url.Parse(base)
	require.NoError(t, err)
	u.Path = "/" + name
	return u.String()
}

// TestMigrations_RoundTripWithTheAuditTrigger: up creates services with the audit trigger, down
// removes the trigger and then the table, and up again works; the unique (service order, item)
// key is what makes the event's redelivery idempotent.
func TestMigrations_RoundTripWithTheAuditTrigger(t *testing.T) {
	url := freshDBURL(t, "si_migration_roundtrip")
	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })

	db := openGorm(t, url)
	count := func(query string) int {
		var n int
		require.NoError(t, db.Raw(query).Scan(&n).Error)
		return n
	}
	hasTable := func() bool {
		return count(`SELECT count(*) FROM information_schema.tables WHERE table_schema = 'public' AND table_name = 'services'`) == 1
	}
	hasTrigger := func() bool {
		return count(`SELECT count(*) FROM pg_trigger WHERE tgname = 'audit_trigger_services'`) == 1
	}

	require.NoError(t, m.Up())
	assert.True(t, hasTable())
	assert.True(t, hasTrigger(), "writes to services are audited")

	insert := `INSERT INTO services (id, service_order_id, service_order_item_id, state) VALUES (gen_random_uuid(), '00000000-0000-0000-0000-000000000001', 'i1', 'active')`
	require.NoError(t, db.Exec(insert).Error)
	assert.Error(t, db.Exec(insert).Error, "(service_order_id, service_order_item_id) is unique")

	hasCancelTable := func() bool {
		return count(`SELECT count(*) FROM information_schema.tables WHERE table_schema = 'public' AND table_name = 'cancelled_product_orders'`) == 1
	}
	hasCancelTrigger := func() bool {
		return count(`SELECT count(*) FROM pg_trigger WHERE tgname = 'audit_trigger_cancelled_product_orders'`) == 1
	}
	assert.True(t, hasCancelTable(), "000003 remembers cancelled product orders")
	assert.True(t, hasCancelTrigger(), "and audits them")
	assert.Error(t, db.Exec(`INSERT INTO cancelled_product_orders (product_order_id) VALUES ('po'), ('po')`).Error, "one row per product order")

	hasTerminatedTable := func() bool {
		return count(`SELECT count(*) FROM information_schema.tables WHERE table_schema = 'public' AND table_name = 'terminated_service_items'`) == 1
	}
	assert.True(t, hasTerminatedTable(), "000004 remembers terminated service items")
	assert.Error(t, db.Exec(`INSERT INTO terminated_service_items (product_order_id, service_order_item_id) VALUES ('po', 'i'), ('po', 'i')`).Error, "one row per item")

	require.NoError(t, m.Steps(-4), "000010 (indexed lookup function) and 000007 to 000009 (its indexes): see audit_index_migrations_test.go")
	require.NoError(t, m.Steps(-1), "000006 down")
	require.NoError(t, m.Steps(-1), "000005 down")
	assert.True(t, hasTerminatedTable())
	require.NoError(t, m.Steps(-1), "000004 down")
	assert.False(t, hasTerminatedTable())
	require.NoError(t, m.Steps(-1), "000003 down")
	assert.False(t, hasCancelTable())
	assert.False(t, hasCancelTrigger())
	assert.True(t, hasTrigger())
	require.NoError(t, m.Steps(-1), "000002 down")
	assert.False(t, hasTrigger())
	assert.True(t, hasTable())
	require.NoError(t, m.Steps(-1), "000001 down")
	assert.False(t, hasTable())

	require.NoError(t, m.Up(), "up again")
	assert.True(t, hasTable())
	assert.True(t, hasTrigger())
	assert.True(t, hasCancelTable())
	assert.True(t, hasTerminatedTable())
}
