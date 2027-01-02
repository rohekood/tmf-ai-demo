package repository_test

import (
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

// Migration 000011 adds cart_items.price_alterations (nullable JSONB): existing rows keep NULL, the
// down drops the column and keeps the rows. It runs in a database of its own.
func TestMigration000011_PriceAlterationsColumnUpAndDown(t *testing.T) {
	base := os.Getenv("DB_URL")
	require.NotEmpty(t, base)
	adminDB, err := gorm.Open(gormPostgres.Open(base), &gorm.Config{})
	require.NoError(t, err)
	dbName := "mig11_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	require.NoError(t, adminDB.Exec("CREATE DATABASE "+dbName).Error)
	t.Cleanup(func() {
		if sqlDB, err := adminDB.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	t.Cleanup(func() { require.NoError(t, adminDB.Exec("DROP DATABASE "+dbName+" WITH (FORCE)").Error) })

	u, err := url.Parse(base)
	require.NoError(t, err)
	u.Path = "/" + dbName
	dbURL := u.String()

	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", dbURL)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	columns := func() int64 {
		return count(t, db, `SELECT count(*) FROM information_schema.columns
			WHERE table_name = 'cart_items' AND column_name = 'price_alterations' AND data_type = 'jsonb'`)
	}

	require.NoError(t, m.Migrate(10))
	assert.Zero(t, columns(), "the column does not exist before 000011")
	cartID, itemID := uuid.NewString(), uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO carts (id, status, version) VALUES (?, 'Active', 1)`, cartID).Error)
	require.NoError(t, db.Exec(`INSERT INTO cart_items (id, cart_id, offering_id, quantity) VALUES (?, ?, ?, 1)`, itemID, cartID, uuid.NewString()).Error)

	require.NoError(t, m.Steps(1))
	assert.EqualValues(t, 1, columns())
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM cart_items WHERE price_alterations IS NULL`), "an existing row has none")

	require.NoError(t, m.Steps(-1))
	assert.Zero(t, columns())
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM cart_items`), "the down keeps the rows")
	require.NoError(t, m.Steps(1))
	assert.EqualValues(t, 1, columns())
}
