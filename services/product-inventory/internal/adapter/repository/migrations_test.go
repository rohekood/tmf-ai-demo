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

// TestMigration000004_DropsPendingOrdersAndRoundTrips: up drops pending_orders, down recreates it
// as migration 000003 defined it, and up again drops it; products is untouched throughout.
func TestMigration000004_DropsPendingOrdersAndRoundTrips(t *testing.T) {
	url := freshDBURL(t, "pi_migration_roundtrip")
	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })

	db := openGorm(t, url)
	hasTable := func(name string) bool {
		var n int
		require.NoError(t, db.Raw(`SELECT count(*) FROM information_schema.tables WHERE table_schema = 'public' AND table_name = ?`, name).Scan(&n).Error)
		return n == 1
	}
	pendingColumns := func() []string {
		var cols []string
		require.NoError(t, db.Raw(`SELECT column_name || ' ' || data_type || ' ' || is_nullable FROM information_schema.columns WHERE table_name = 'pending_orders' ORDER BY ordinal_position`).Scan(&cols).Error)
		return cols
	}
	version := func() uint {
		v, dirty, err := m.Version()
		require.NoError(t, err)
		require.False(t, dirty)
		return v
	}

	require.NoError(t, m.Migrate(3))
	require.True(t, hasTable("pending_orders"), "000003 creates it")
	want := pendingColumns()
	require.Len(t, want, 5)

	require.NoError(t, m.Steps(1), "000004 up")
	assert.EqualValues(t, 4, version())
	assert.False(t, hasTable("pending_orders"), "000004 up drops it")
	assert.True(t, hasTable("products"))

	require.NoError(t, m.Steps(-1), "000004 down")
	assert.EqualValues(t, 3, version())
	assert.Equal(t, want, pendingColumns(), "000004 down recreates it as 000003 defined it")
	require.NoError(t, db.Exec(`INSERT INTO pending_orders (order_id) VALUES (gen_random_uuid())`).Error)

	require.NoError(t, m.Steps(1), "000004 up again")
	assert.EqualValues(t, 4, version())
	assert.False(t, hasTable("pending_orders"))
}

// TestMigration000005_TerminationDateRoundTrips: up adds termination_date, constrained to be set
// exactly when the status is terminated; down drops it and keeps the products.
func TestMigration000005_TerminationDateRoundTrips(t *testing.T) {
	url := freshDBURL(t, "pi_migration_termination")
	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	db := openGorm(t, url)
	hasColumn := func() bool {
		var n int
		require.NoError(t, db.Raw(`SELECT count(*) FROM information_schema.columns WHERE table_name = 'products' AND column_name = 'termination_date'`).Scan(&n).Error)
		return n == 1
	}
	insert := func(status, date string) error {
		return db.Exec(`INSERT INTO products (id, order_id, order_item_id, quantity, status, termination_date)
			VALUES (gen_random_uuid(), gen_random_uuid(), 'i', 1, ?, NULLIF(?, '')::timestamptz)`, status, date).Error
	}

	require.NoError(t, m.Migrate(4))
	require.False(t, hasColumn())
	require.NoError(t, db.Exec(`INSERT INTO products (id, order_id, order_item_id, quantity, status)
		VALUES (gen_random_uuid(), gen_random_uuid(), 'i', 1, 'created')`).Error)

	require.NoError(t, m.Steps(1), "000005 up")
	assert.True(t, hasColumn())
	assert.NoError(t, insert("terminated", "2026-12-28T10:00:00Z"))
	assert.Error(t, insert("terminated", ""), "terminated needs its date")
	assert.Error(t, insert("created", "2026-12-28T10:00:00Z"), "a live product has no termination date")

	require.NoError(t, m.Steps(-1), "000005 down")
	assert.False(t, hasColumn())
	var n int
	require.NoError(t, db.Raw(`SELECT count(*) FROM products`).Scan(&n).Error)
	assert.Equal(t, 2, n)
}
