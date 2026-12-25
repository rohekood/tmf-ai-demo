package repository_test

import (
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMigrationsRoundTripAndSeedTheDemoPolicies walks the schema up and down, and pins the demo
// policies 000003 seeds: the rules the compose smoke and the docs rely on.
func TestMigrationsRoundTripAndSeedTheDemoPolicies(t *testing.T) {
	url := freshDB(t, "cfg_migrations")
	m, err := migrate.New(migrationsDir, url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	db := openGorm(t, url)

	count := func(q string) int {
		var n int
		require.NoError(t, db.Raw(q).Scan(&n).Error)
		return n
	}
	require.NoError(t, m.Migrate(2))
	assert.Zero(t, count(`SELECT count(*) FROM policies`), "the schema alone seeds nothing")
	assert.Equal(t, 1, count(`SELECT count(*) FROM pg_trigger WHERE tgname = 'audit_trigger_policies'`))

	require.NoError(t, m.Steps(1), "000003 up")
	type seeded struct {
		ID, LifecycleStatus, Rules string
	}
	var rows []seeded
	require.NoError(t, db.Raw(`SELECT id, lifecycle_status, rules::text AS rules FROM policies ORDER BY id`).Scan(&rows).Error)
	require.Len(t, rows, 3)
	assert.Equal(t, []string{"one-device-per-order", "router-requires-access", "single-access-line"}, []string{rows[0].ID, rows[1].ID, rows[2].ID})
	for _, r := range rows {
		assert.Equal(t, "Active", r.LifecycleStatus)
	}
	assert.JSONEq(t, `[{"ruleType":"maxQuantity","subject":{"category":"Devices"},"max":1}]`, rows[0].Rules)
	assert.JSONEq(t, `[{"ruleType":"requires","subject":{"offering":"Wifi 6 Router"},"target":{"category":"Internet"}}]`, rows[1].Rules)
	assert.JSONEq(t, `[{"ruleType":"excludes","subject":{"offering":"Fiber Internet 1000"},"target":{"offering":"Fiber Internet 500 Installed"}}]`, rows[2].Rules)

	// A policy the operator added survives 000003 down: only the seeded rows are removed.
	require.NoError(t, db.Exec(`INSERT INTO policies (id, name, lifecycle_status) VALUES ('mine', 'Mine', 'Inactive')`).Error)
	require.NoError(t, m.Steps(-1), "000003 down")
	assert.Equal(t, 1, count(`SELECT count(*) FROM policies`))
	require.NoError(t, m.Steps(-1), "000002 down")
	assert.Zero(t, count(`SELECT count(*) FROM pg_trigger WHERE tgname = 'audit_trigger_policies'`))
	require.NoError(t, m.Steps(-1), "000001 down")
	assert.Zero(t, count(`SELECT count(*) FROM information_schema.tables WHERE table_name = 'policies'`))
	require.NoError(t, m.Up(), "and up again")

	// The status check constraint refuses anything but Active and Inactive.
	assert.Error(t, db.Exec(`INSERT INTO policies (id, name, lifecycle_status) VALUES ('x', 'X', 'Retired')`).Error)
}
