package repository_test

import (
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Migration 000005 (the one-time fee columns) is exercised by every repository test going up;
// this runs it down and up again on populated carts/cart_items tables, in a database of its own so
// the other tests' schema is never rolled back under them. Down drops the fee columns and keeps
// every other column of every row; up adds them back as 0, so a re-applied migration is a no-fee cart.
func TestMigration000005_DownAndUpOnPopulatedTables(t *testing.T) {
	base := os.Getenv("DB_URL")
	require.NotEmpty(t, base)
	adminDB, err := gorm.Open(gormPostgres.Open(base), &gorm.Config{})
	require.NoError(t, err)
	dbName := "mig5_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	require.NoError(t, adminDB.Exec("CREATE DATABASE "+dbName).Error)
	t.Cleanup(func() {
		if sqlDB, err := adminDB.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	// Registered after the admin-connection close, so (LIFO) it runs before it and after the test
	// database's own connections are closed: the private database is dropped, not left behind.
	t.Cleanup(func() {
		require.NoError(t, adminDB.Exec("DROP DATABASE "+dbName+" WITH (FORCE)").Error)
		var n int64
		require.NoError(t, adminDB.Raw("SELECT count(*) FROM pg_database WHERE datname = ?", dbName).Scan(&n).Error)
		assert.Zero(t, n, "database %s still exists after cleanup", dbName)
	})

	u, err := url.Parse(base)
	require.NoError(t, err)
	u.Path = "/" + dbName
	dbURL := u.String()

	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", dbURL)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	require.NoError(t, m.Migrate(5))

	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})

	cartID, itemID := uuid.NewString(), uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO carts (id, customer_id, status, version, total_price_amount, total_price_currency,
		total_net_amount, total_tax_amount, tax_rate, total_one_time_amount, total_one_time_net_amount,
		total_one_time_tax_amount, one_time_tax_rate)
		VALUES (?, ?, 'Active', 3, 99.20, 'EUR', 80, 19.20, 0.24, 217.80, 198, 19.80, 0.1)`, cartID, uuid.NewString()).Error)
	require.NoError(t, db.Exec(`INSERT INTO cart_items (id, cart_id, offering_id, quantity, unit_amount, currency,
		one_time_unit_amount, one_time_tax_rate, one_time_net_amount, one_time_tax_amount)
		VALUES (?, ?, ?, 2, 40, 'EUR', 99, 0.1, 198, 19.80)`, itemID, cartID, uuid.NewString()).Error)

	columns := func(table string) []string {
		var cols []string
		require.NoError(t, db.Raw(`SELECT column_name FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = ?`, table).Scan(&cols).Error)
		return cols
	}
	feeCols := map[string][]string{
		"carts":      {"total_one_time_amount", "total_one_time_net_amount", "total_one_time_tax_amount", "one_time_tax_rate"},
		"cart_items": {"one_time_unit_amount", "one_time_tax_rate", "one_time_net_amount", "one_time_tax_amount"},
	}

	// Down: the fee columns are gone, the rows and every recurring value stay.
	require.NoError(t, m.Steps(-1))
	version, dirty, err := m.Version()
	require.NoError(t, err)
	assert.Equal(t, uint(4), version)
	assert.False(t, dirty)
	for table, cols := range feeCols {
		for _, c := range cols {
			assert.NotContains(t, columns(table), c, "%s.%s after down", table, c)
		}
	}
	var cart struct {
		Version  int
		Total    float64
		Net      float64
		Quantity int
		Unit     float64
	}
	require.NoError(t, db.Raw(`SELECT c.version AS version, c.total_price_amount AS total, c.total_net_amount AS net,
		i.quantity AS quantity, i.unit_amount AS unit
		FROM carts c JOIN cart_items i ON i.cart_id = c.id WHERE c.id = ?`, cartID).Scan(&cart).Error)
	assert.Equal(t, 3, cart.Version)
	assert.Equal(t, 99.2, cart.Total)
	assert.Equal(t, 80.0, cart.Net)
	assert.Equal(t, 2, cart.Quantity)
	assert.Equal(t, 40.0, cart.Unit)

	// Up again: the columns return as NOT NULL DEFAULT 0 on the populated rows (the dropped fee is
	// not recoverable: it is re-priced by the next cmd.cart.price.update), and a new row defaults to 0.
	require.NoError(t, m.Migrate(5))
	version, dirty, err = m.Version()
	require.NoError(t, err)
	assert.Equal(t, uint(5), version)
	assert.False(t, dirty)
	for table, cols := range feeCols {
		for _, c := range cols {
			assert.Contains(t, columns(table), c, "%s.%s after up", table, c)
			var sum float64
			require.NoError(t, db.Raw(fmt.Sprintf("SELECT COALESCE(SUM(%s), 0) FROM %s", c, table)).Scan(&sum).Error)
			assert.Zero(t, sum, "%s.%s of an existing row is 0 after up", table, c)
		}
	}
	require.NoError(t, db.Exec(`INSERT INTO carts (id, status, version) VALUES (?, 'Active', 1)`, uuid.NewString()).Error)
	var survivors int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM cart_items WHERE id = ? AND quantity = 2 AND unit_amount = 40`, itemID).Scan(&survivors).Error)
	assert.EqualValues(t, 1, survivors)
}
