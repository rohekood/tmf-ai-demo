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
	require.EqualValues(t, 7, version())
	require.NoError(t, m.Steps(-3), "000007, 000006 and 000005 down")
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
