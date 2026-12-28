// Package pgtest_test holds the tests that run the erasure kit's SQL templates against a real
// Postgres (testcontainers). It is a module of its own, with no non-test code, so that the Postgres
// driver and the testcontainers Postgres module are not requirements of tmf/pkg: a requirement of
// pkg is in the module graph of every service and would change every service's go.sum.
package pgtest_test

import (
	"context"
	"database/sql"
	"log"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcPostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"tmf/pkg/erasure"
)

var (
	pgC    *tcPostgres.PostgresContainer
	pgURL  string
	pgOnce sync.Once
)

func TestMain(m *testing.M) {
	code := m.Run()
	if pgC != nil {
		_ = pgC.Terminate(context.Background())
	}
	os.Exit(code)
}

func postgresURL(t *testing.T) string {
	t.Helper()
	pgOnce.Do(func() {
		ctx := context.Background()
		var err error
		pgC, err = tcPostgres.Run(ctx, "postgres:15",
			tcPostgres.WithDatabase("kit"), tcPostgres.WithUsername("kit"), tcPostgres.WithPassword("kit"),
			testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).WithStartupTimeout(60*time.Second)))
		if err != nil {
			log.Fatalf("start postgres: %v", err)
		}
		if pgURL, err = pgC.ConnectionString(ctx, "sslmode=disable"); err != nil {
			log.Fatalf("postgres url: %v", err)
		}
	})
	return pgURL
}

// pgxConnString returns the connection string of the server in base, for database name.
func pgxConnString(base, name string) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	u.Path = "/" + name
	return u.String(), nil
}

// freshDB creates an empty database on the shared server, so each test starts from nothing.
func freshDB(t *testing.T, name string) *sql.DB {
	t.Helper()
	admin, err := sql.Open("pgx", postgresURL(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	_, err = admin.Exec(`CREATE DATABASE ` + name)
	require.NoError(t, err)

	cfg, err := pgxConnString(postgresURL(t), name)
	require.NoError(t, err)
	db, err := sql.Open("pgx", cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func testKeys(t *testing.T) *erasure.Keys {
	t.Helper()
	vals := map[string]string{erasure.EnvRefKey: strings.Repeat("ab", 32), erasure.EnvLedgerKey: strings.Repeat("cd", 32)}
	k, err := erasure.LoadKeys(func(n string) string { return vals[n] })
	require.NoError(t, err)
	return k
}
