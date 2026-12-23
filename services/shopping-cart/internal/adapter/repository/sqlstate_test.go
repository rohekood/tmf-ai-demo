package repository_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"tmf/pkg/rabbitmq"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// This is a pkg/rabbitmq contract test that lives in shopping-cart only because pkg must stay
// driver-free and this module already depends on both drivers. The gorm path, where a real
// PostgreSQL error comes back out of gorm, is covered with a real database in
// TestIsPermanent_ThroughGormRealDatabase below and in permanent_error_test.go (repository code).
//
// IsPermanent recognises a database error through its SQLState() method, with no driver import
// in pkg. This pins that contract against the real error types of both PostgreSQL drivers, so a
// driver release that renames or changes SQLState() fails here and not in production, where a
// bad value would be retried (or a transient error dead-lettered).
func TestIsPermanent_RealDriverSQLStates(t *testing.T) {
	cases := []struct {
		name      string
		err       error
		permanent bool
	}{
		{"pgconn 22P02 invalid text representation", &pgconn.PgError{Code: "22P02"}, true},
		{"pgconn 22001 string data right truncation", &pgconn.PgError{Code: "22001"}, true},
		{"pgconn 22003 numeric value out of range", &pgconn.PgError{Code: "22003"}, true},
		{"pgconn 23505 unique violation", &pgconn.PgError{Code: "23505"}, false},
		{"pgconn 40P01 deadlock", &pgconn.PgError{Code: "40P01"}, false},
		{"pgconn 40001 serialization failure", &pgconn.PgError{Code: "40001"}, false},
		{"pgconn 08006 connection failure", &pgconn.PgError{Code: "08006"}, false},
		{"pgconn empty code", &pgconn.PgError{}, false},
		{"pq 22P02 invalid text representation", &pq.Error{Code: "22P02"}, true},
		{"pq 22001 string data right truncation", &pq.Error{Code: "22001"}, true},
		{"pq 22003 numeric value out of range", &pq.Error{Code: "22003"}, true},
		{"pq 23505 unique violation", &pq.Error{Code: "23505"}, false},
		{"pq 40P01 deadlock", &pq.Error{Code: "40P01"}, false},
		{"pq 57014 query cancelled", &pq.Error{Code: "57014"}, false},
		{"wrapped pgconn 22P02", fmt.Errorf("upsert price: %w", &pgconn.PgError{Code: "22P02"}), true},
		{"wrapped pq 22003", fmt.Errorf("upsert price: %w", &pq.Error{Code: "22003"}), true},
		{"joined pgconn 22001", errors.Join(errors.New("context"), &pgconn.PgError{Code: "22001"}), true},
		{"wrapped pgconn 40P01", fmt.Errorf("tx: %w", &pgconn.PgError{Code: "40P01"}), false},
		{"plain error", errors.New("boom"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.permanent, rabbitmq.IsPermanent(tc.err))
		})
	}
}

// Real statements run against the testcontainers PostgreSQL through gorm, exactly as the
// repository does, so the error IsPermanent sees is the one gorm hands back (not a constructed
// value): class 22 data exceptions are permanent, everything else stays retryable.
func TestIsPermanent_ThroughGormRealDatabase(t *testing.T) {
	db := setupDB(t)
	ctx := context.Background()
	require.NoError(t, db.WithContext(ctx).Exec("CREATE TEMP TABLE sqlstate_probe (id int PRIMARY KEY, label varchar(1))").Error)
	// Temp tables are per connection; pin one so the later statements see it.
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.WithContext(ctx).Exec("INSERT INTO sqlstate_probe VALUES (1)").Error)

	cases := []struct {
		name      string
		sql       string
		sqlState  string
		permanent bool
	}{
		{"invalid text representation", "SELECT 'x'::int", "22P02", true},
		{"string data right truncation", "INSERT INTO sqlstate_probe VALUES (2, 'abc')", "22001", true},
		{"numeric value out of range", "SELECT 99999999999::int", "22003", true},
		{"division by zero", "SELECT 1/0", "22012", true},
		{"unique violation", "INSERT INTO sqlstate_probe VALUES (1)", "23505", false},
		{"undefined table", "SELECT * FROM no_such_table_probe", "42P01", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := db.WithContext(ctx).Exec(tc.sql).Error
			require.Error(t, err)
			var sqlStateErr interface{ SQLState() string }
			require.True(t, errors.As(err, &sqlStateErr), "gorm error carries SQLState: %v", err)
			assert.Equal(t, tc.sqlState, sqlStateErr.SQLState())
			assert.Equal(t, tc.permanent, rabbitmq.IsPermanent(err))
			assert.Equal(t, tc.permanent, rabbitmq.IsPermanent(fmt.Errorf("wrapped: %w", err)))
		})
	}
}
