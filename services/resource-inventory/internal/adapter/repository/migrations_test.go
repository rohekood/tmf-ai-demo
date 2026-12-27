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

// TestMigrations_RoundTripWithTheAuditTrigger: up creates resources with the audit trigger, down
// removes the trigger and then the table, and up again works; the unique (resource order, item)
// key is what makes the events' redelivery idempotent, and the checks keep the state and the
// retirement time consistent.
func TestMigrations_RoundTripWithTheAuditTrigger(t *testing.T) {
	url := freshDBURL(t, "ri_migration_roundtrip")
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
		return count(`SELECT count(*) FROM information_schema.tables WHERE table_schema = 'public' AND table_name = 'resources'`) == 1
	}
	hasTrigger := func() bool {
		return count(`SELECT count(*) FROM pg_trigger WHERE tgname = 'audit_trigger_resources'`) == 1
	}

	require.NoError(t, m.Up())
	assert.True(t, hasTable())
	assert.True(t, hasTrigger(), "writes to resources are audited")

	insert := func(item, state, retired string) error {
		return db.Exec(`INSERT INTO resources (id, resource_order_id, resource_order_item_id, name, state, retired_at)
			VALUES (gen_random_uuid(), '00000000-0000-0000-0000-000000000001', ?, 'OLT-01/1/1', ?, `+retired+`)`, item, state).Error
	}
	require.NoError(t, insert("i1", "reserved", "NULL"))
	assert.Error(t, insert("i1", "reserved", "NULL"), "(resource_order_id, resource_order_item_id) is unique")
	assert.Error(t, insert("i2", "active", "NULL"), "only the four lifecycle states")
	assert.Error(t, insert("i3", "retired", "NULL"), "a retired resource has a retirement time")
	assert.Error(t, insert("i4", "reserved", "now()"), "only a retired resource has one")
	require.NoError(t, insert("i5", "retired", "now()"))

	assert.Equal(t, 1, count(`SELECT count(*) FROM pg_trigger WHERE tgname = 'audit_trigger_service_activations'`), "the activation markers are audited")
	require.NoError(t, db.Exec(`INSERT INTO service_activations (external_id, completed_at) VALUES ('so:1', now())`).Error)
	assert.Error(t, db.Exec(`INSERT INTO service_activations (external_id, completed_at) VALUES ('so:1', now())`).Error, "one marker per activation")

	require.NoError(t, m.Steps(-1), "000003 down")
	assert.Equal(t, 0, count(`SELECT count(*) FROM information_schema.tables WHERE table_name = 'service_activations'`))
	assert.True(t, hasTrigger())
	require.NoError(t, m.Steps(-1), "000002 down")
	assert.False(t, hasTrigger())
	assert.True(t, hasTable())
	require.NoError(t, m.Steps(-1), "000001 down")
	assert.False(t, hasTable())

	require.NoError(t, m.Up(), "up again")
	assert.True(t, hasTable())
	assert.Equal(t, 1, count(`SELECT count(*) FROM information_schema.tables WHERE table_name = 'service_activations'`))
	assert.True(t, hasTrigger())
}
