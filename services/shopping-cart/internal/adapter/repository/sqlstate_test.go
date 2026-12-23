package repository_test

import (
	"errors"
	"fmt"
	"testing"

	"tmf/pkg/rabbitmq"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
)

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
