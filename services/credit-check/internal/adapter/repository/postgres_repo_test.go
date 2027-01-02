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
	require.NoError(t, m.Steps(-16))
	var exists bool
	for _, table := range []string{"credit_history", "credit_exemptions"} {
		require.NoError(t, db.Raw(`SELECT to_regclass(?) IS NOT NULL`, table).Scan(&exists).Error)
		assert.False(t, exists, table)
	}
	require.NoError(t, m.Up())
	for _, table := range []string{"credit_history", "credit_exemptions"} {
		require.NoError(t, db.Raw(`SELECT to_regclass(?) IS NOT NULL`, table).Scan(&exists).Error)
		assert.True(t, exists, table)
	}
}

func sinceOf(t *testing.T, db *gorm.DB, id string) (since time.Time, defaults int, arrears float64) {
	t.Helper()
	got, err := repository.NewHistoryStore(db).Find(context.Background(), id)
	require.NoError(t, err)
	return got.CustomerSince, got.DefaultsLast24Months, got.ArrearsAmount
}

// A customer with no row gets one, with a clean record and the learned date.
func TestRecordCustomerSince_CreatesTheRow(t *testing.T) {
	db := migrated(t, "since_create")
	since := time.Date(2023, 5, 1, 8, 0, 0, 0, time.UTC)

	require.NoError(t, repository.NewCustomerSinceStore(db, testKeys).RecordCustomerSince(context.Background(), "c-1", since))

	got, defaults, arrears := sinceOf(t, db, "c-1")
	assert.True(t, since.Equal(got), "since %v", got)
	assert.Zero(t, defaults)
	assert.Zero(t, arrears)
}

// The earliest date wins: an earlier operator-seeded date survives, a later one is replaced, and
// the operator's defaults and arrears are never touched.
func TestRecordCustomerSince_KeepsTheEarliestDateAndTheOperatorsFacts(t *testing.T) {
	db := migrated(t, "since_earliest")
	store := repository.NewCustomerSinceStore(db, testKeys)
	ctx := context.Background()
	early := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	late := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, db.Exec(`INSERT INTO credit_history (customer_id, customer_since, defaults_last_24_months, arrears_amount)
		VALUES ('seeded', ?, 2, 50)`, early).Error)
	require.NoError(t, db.Exec(`INSERT INTO credit_history (customer_id, customer_since) VALUES ('later', ?)`, late).Error)
	require.NoError(t, db.Exec(`INSERT INTO credit_history (customer_id, defaults_last_24_months) VALUES ('unknown', 1)`).Error)

	require.NoError(t, store.RecordCustomerSince(ctx, "seeded", late))
	require.NoError(t, store.RecordCustomerSince(ctx, "later", early))
	require.NoError(t, store.RecordCustomerSince(ctx, "unknown", late))

	got, defaults, arrears := sinceOf(t, db, "seeded")
	assert.True(t, early.Equal(got), "seeded %v", got)
	assert.Equal(t, 2, defaults)
	assert.InDelta(t, 50, arrears, 0.001)
	got, _, _ = sinceOf(t, db, "later")
	assert.True(t, early.Equal(got), "later %v", got)
	got, defaults, _ = sinceOf(t, db, "unknown")
	assert.True(t, late.Equal(got), "unknown %v", got)
	assert.Equal(t, 1, defaults)
}

// Idempotent: the same date again writes nothing (no update, no audit row).
func TestRecordCustomerSince_IsIdempotent(t *testing.T) {
	db := migrated(t, "since_idem")
	store := repository.NewCustomerSinceStore(db, testKeys)
	since := time.Date(2023, 5, 1, 8, 0, 0, 0, time.UTC)
	require.NoError(t, store.RecordCustomerSince(context.Background(), "c-1", since))
	require.NoError(t, store.RecordCustomerSince(context.Background(), "c-1", since))
	require.NoError(t, store.RecordCustomerSince(context.Background(), "c-1", since.Add(time.Hour)))

	var n int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE table_name = 'credit_history' AND new_data->>'customer_id' = 'c-1'`).Scan(&n).Error)
	assert.EqualValues(t, 1, n, "only the insert is audited")
}

func TestRecordCustomerSince_ReportsADatabaseFailure(t *testing.T) {
	db := openGorm(t, strings.TrimSpace(dbURL)) // no credit_history table here
	require.Error(t, repository.NewCustomerSinceStore(db, testKeys).RecordCustomerSince(context.Background(), "c-1", time.Now()))
}
