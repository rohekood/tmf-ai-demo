package repository_test

import (
	"os"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// referencePolicies is the operator seed (scripts/seed/seed-reference-data.sh policies).
const referencePolicies = "../../../../../scripts/seed/product-configurator-policies.sql"

// oldSeedMigration is 000003_demo_policies.up.sql verbatim from git history: what a database that
// applied it holds, and what the operator seed must leave on a fresh one.
const oldSeedMigration = "testdata/old_000003_demo_policies.up.sql"

func execFile(t *testing.T, db *gorm.DB, path string) {
	t.Helper()
	sql, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, db.Exec(string(sql)).Error)
}

func countRows(t *testing.T, db *gorm.DB, q string) int {
	t.Helper()
	var n int
	require.NoError(t, db.Raw(q).Scan(&n).Error)
	return n
}

// A fresh database migrates to the schema alone: no policy, whatever the number of migrations.
// The same files walk down and up again.
func TestMigrationsAreSchemaOnlyAndRoundTrip(t *testing.T) {
	url := freshDB(t, "cfg_migrations")
	m, err := migrate.New(migrationsDir, url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	db := openGorm(t, url)

	require.NoError(t, m.Up())
	assert.Zero(t, countRows(t, db, `SELECT count(*) FROM policies`), "a fresh database has no policy")
	assert.Equal(t, 1, countRows(t, db, `SELECT count(*) FROM pg_trigger WHERE tgname = 'audit_trigger_policies'`))
	v, dirty, err := m.Version()
	require.NoError(t, err)
	assert.Equal(t, uint(3), v)
	assert.False(t, dirty)

	// A policy the operator added survives 000003 down: it deletes nothing.
	require.NoError(t, db.Exec(`INSERT INTO policies (id, name, lifecycle_status) VALUES ('mine', 'Mine', 'Inactive')`).Error)
	require.NoError(t, m.Steps(-1), "000003 down")
	assert.Equal(t, 1, countRows(t, db, `SELECT count(*) FROM policies`))
	require.NoError(t, m.Steps(-1), "000002 down")
	assert.Zero(t, countRows(t, db, `SELECT count(*) FROM pg_trigger WHERE tgname = 'audit_trigger_policies'`))
	require.NoError(t, m.Steps(-1), "000001 down")
	assert.Zero(t, countRows(t, db, `SELECT count(*) FROM information_schema.tables WHERE table_name = 'policies'`))
	require.NoError(t, m.Up(), "and up again")
	assert.Zero(t, countRows(t, db, `SELECT count(*) FROM policies`))

	// The status check constraint refuses anything but Active and Inactive.
	assert.Error(t, db.Exec(`INSERT INTO policies (id, name, lifecycle_status) VALUES ('x', 'X', 'Retired')`).Error)
}

// A database that applied the old seed migration (version 3, three policies, one of them edited
// and one deleted by an operator) upgrades without a change and without a dirty flag: the new
// 000003 is a no-op, and the operator's data is exactly as it was.
func TestUpgradeFromTheSeedingMigrationKeepsTheOperatorsData(t *testing.T) {
	url := freshDB(t, "cfg_upgrade")
	m, err := migrate.New(migrationsDir, url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	db := openGorm(t, url)

	// The state the old release left: schema at version 2, the seed rows inserted, version 3 recorded.
	require.NoError(t, m.Migrate(2))
	execFile(t, db, oldSeedMigration)
	require.NoError(t, db.Exec(`UPDATE policies SET description = 'edited by an operator' WHERE id = 'single-access-line'`).Error)
	require.NoError(t, db.Exec(`DELETE FROM policies WHERE id = 'one-device-per-order'`).Error)
	require.NoError(t, db.Exec(`UPDATE schema_migrations SET version = 3, dirty = false`).Error)

	require.ErrorIs(t, m.Up(), migrate.ErrNoChange, "the stored version 3 is the newest file: nothing to apply")
	v, dirty, err := m.Version()
	require.NoError(t, err)
	assert.Equal(t, uint(3), v)
	assert.False(t, dirty)
	assert.Equal(t, 2, countRows(t, db, `SELECT count(*) FROM policies`))
	assert.Equal(t, 1, countRows(t, db, `SELECT count(*) FROM policies WHERE description = 'edited by an operator'`))

	// The operator seed on that database changes nothing it already has, and restores the deleted row.
	loadSeed(t, db)
	assert.Equal(t, 3, countRows(t, db, `SELECT count(*) FROM policies`))
	assert.Equal(t, 1, countRows(t, db, `SELECT count(*) FROM policies WHERE description = 'edited by an operator'`), "an edited policy is not overwritten")
}

// The operator seed loads the three reference policies, twice with the same result, and the rules
// are the ones compose and the docs rely on.
func TestReferencePoliciesSeedIsIdempotent(t *testing.T) {
	url := freshDB(t, "cfg_seed")
	m, err := migrate.New(migrationsDir, url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	require.NoError(t, m.Up())
	db := openGorm(t, url)

	loadSeed(t, db)
	loadSeed(t, db)
	type row struct{ ID, LifecycleStatus, Rules string }
	var rows []row
	require.NoError(t, db.Raw(`SELECT id, lifecycle_status, rules::text AS rules FROM policies ORDER BY id`).Scan(&rows).Error)
	require.Len(t, rows, 3)
	assert.Equal(t, []string{"one-device-per-order", "router-requires-access", "single-access-line"}, []string{rows[0].ID, rows[1].ID, rows[2].ID})
	for _, r := range rows {
		assert.Equal(t, "Active", r.LifecycleStatus)
	}
	assert.JSONEq(t, `[{"ruleType":"maxQuantity","subject":{"category":"Devices"},"max":1}]`, rows[0].Rules)
	assert.JSONEq(t, `[{"ruleType":"requires","subject":{"offering":"Wifi 6 Router"},"target":{"category":"Internet"}}]`, rows[1].Rules)
	assert.JSONEq(t, `[{"ruleType":"excludes","subject":{"offering":"Fiber Internet 1000"},"target":{"offering":"Fiber Internet 500 Installed"}}]`, rows[2].Rules)
	assert.Equal(t, 3, countRows(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'policies' AND action = 'I'`), "the seed is audited, once per row")
}

func loadSeed(t *testing.T, db *gorm.DB) {
	t.Helper()
	execFile(t, db, referencePolicies)
}

// The operator seed leaves exactly the rows the old migration inserted: every column of the three
// policies (created_at and updated_at are now() in both: left out).
func TestReferencePoliciesSeedEqualsTheRowsTheOldMigrationInserted(t *testing.T) {
	dump := func(name string, load func(*gorm.DB)) string {
		url := freshDB(t, name)
		m, err := migrate.New(migrationsDir, url)
		require.NoError(t, err)
		t.Cleanup(func() { _, _ = m.Close() })
		require.NoError(t, m.Up())
		db := openGorm(t, url)
		load(db)
		var rows string
		require.NoError(t, db.Raw(`SELECT COALESCE(jsonb_agg(to_jsonb(p) - 'created_at' - 'updated_at' ORDER BY id), '[]')::text FROM policies p`).Scan(&rows).Error)
		return rows
	}
	old := dump("cfg_old_seed", func(db *gorm.DB) { execFile(t, db, oldSeedMigration) })
	require.Contains(t, old, "The demo ships one device per order.", "the fixture is what the old migration left")
	fresh := dump("cfg_new_seed", func(db *gorm.DB) { loadSeed(t, db) })
	assert.JSONEq(t, old, fresh)
}
