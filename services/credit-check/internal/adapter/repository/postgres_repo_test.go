package repository_test

import (
	"context"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/services/credit-check/internal/adapter/repository"
)

const migrationsDir = "file://../../infrastructure/postgres/migrations"

func openGorm(t *testing.T, dsn string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(gormPostgres.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

// freshDB creates an empty database next to the shared test one and migrates it up.
func freshDB(t *testing.T, name string) (*gorm.DB, *migrate.Migrate) {
	t.Helper()
	base := strings.TrimSpace(dbURL)
	admin := openGorm(t, base)
	require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
	t.Cleanup(func() { _ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)").Error })
	u, err := url.Parse(base)
	require.NoError(t, err)
	u.Path = "/" + name
	m, err := migrate.New(migrationsDir, u.String())
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	return openGorm(t, u.String()), m
}

func migrated(t *testing.T, name string) *gorm.DB {
	t.Helper()
	db, m := freshDB(t, name)
	require.NoError(t, m.Up())
	return db
}

func TestFind_ReadsTheStoredHistory(t *testing.T) {
	db := migrated(t, "find_stored")
	since := time.Date(2022, 3, 1, 10, 0, 0, 0, time.UTC)
	require.NoError(t, db.Exec(`INSERT INTO credit_history (customer_id, customer_since, defaults_last_24_months, arrears_amount)
		VALUES ('c-1', ?, 2, 123.45)`, since).Error)

	got, err := repository.NewHistoryStore(db).Find(context.Background(), "c-1")

	require.NoError(t, err)
	assert.True(t, since.Equal(got.CustomerSince), "customer since %v", got.CustomerSince)
	assert.Equal(t, 2, got.DefaultsLast24Months)
	assert.InDelta(t, 123.45, got.ArrearsAmount, 0.001)
}

// An unknown customer-since stays unknown (tenure 0), it is not the zero epoch of a column default.
func TestFind_NoCustomerSinceIsUnknown(t *testing.T) {
	db := migrated(t, "find_nosince")
	require.NoError(t, db.Exec(`INSERT INTO credit_history (customer_id) VALUES ('c-1')`).Error)

	got, err := repository.NewHistoryStore(db).Find(context.Background(), "c-1")

	require.NoError(t, err)
	assert.True(t, got.CustomerSince.IsZero())
	assert.Zero(t, got.DefaultsLast24Months)
	assert.Zero(t, got.ArrearsAmount)
}

// A customer with no row has a clean record, not an error.
func TestFind_UnknownCustomerHasACleanHistory(t *testing.T) {
	got, err := repository.NewHistoryStore(migrated(t, "find_unknown")).Find(context.Background(), "nobody")
	require.NoError(t, err)
	assert.Zero(t, got)
}

// An unreadable store is an error, never a clean record.
func TestFind_ReportsADatabaseFailure(t *testing.T) {
	db := openGorm(t, strings.TrimSpace(dbURL)) // no credit_history table here
	_, err := repository.NewHistoryStore(db).Find(context.Background(), "c-1")
	require.Error(t, err)
}

func TestSchema_RejectsNegativeFacts(t *testing.T) {
	db := migrated(t, "schema_checks")
	require.Error(t, db.Exec(`INSERT INTO credit_history (customer_id, defaults_last_24_months) VALUES ('c-1', -1)`).Error)
	require.Error(t, db.Exec(`INSERT INTO credit_history (customer_id, arrears_amount) VALUES ('c-2', -0.01)`).Error)
}

// Operator writes are audited, like every table of the platform.
func TestSchema_AuditsWrites(t *testing.T) {
	db := migrated(t, "schema_audit")
	require.NoError(t, db.Exec(`INSERT INTO credit_history (customer_id, defaults_last_24_months) VALUES ('c-1', 1)`).Error)
	var n int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE table_name = 'credit_history' AND action = 'I' AND new_data->>'customer_id' = 'c-1'`).Scan(&n).Error)
	assert.EqualValues(t, 1, n)
}

// Every migration walks down and up again.
func TestMigrations_RoundTrip(t *testing.T) {
	db, m := freshDB(t, "migration_roundtrip")
	require.NoError(t, m.Up())
	require.NoError(t, m.Steps(-2))
	var exists bool
	require.NoError(t, db.Raw(`SELECT to_regclass('credit_history') IS NOT NULL`).Scan(&exists).Error)
	assert.False(t, exists)
	require.NoError(t, m.Up())
	require.NoError(t, db.Raw(`SELECT to_regclass('credit_history') IS NOT NULL`).Scan(&exists).Error)
	assert.True(t, exists)
}
