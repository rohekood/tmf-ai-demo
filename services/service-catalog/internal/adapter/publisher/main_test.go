package publisher_test

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/api/types/network"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	pgContainer "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/services/service-catalog/internal/adapter/repository"
)

// adminURL is the test Postgres, set by TestMain; every test gets a database of its own on it.
var adminURL string

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

func runTests(m *testing.M) int {
	ctx := context.Background()
	pg, err := pgContainer.Run(ctx, "postgres:15",
		pgContainer.WithDatabase("admin_db"),
		pgContainer.WithUsername("postgres"),
		pgContainer.WithPassword("password"),
		// Ready means a query over the published port succeeds (the initial throw-away server only
		// listens on a unix socket, and the host mapping can lag the log line), polled until the
		// timeout. The ForSQL wait is an unproven mitigation for a one-off 64s startup failure (not
		// reproduced); if it recurs elsewhere, move the wait into one shared test helper.
		testcontainers.WithWaitStrategy(
			wait.ForSQL("5432/tcp", "pgx", func(host string, port network.Port) string {
				return fmt.Sprintf("postgres://postgres:password@%s:%s/admin_db?sslmode=disable", host, port.Port())
			}).WithStartupTimeout(60*time.Second).WithPollInterval(250*time.Millisecond)),
	)
	// Terminate even when Run fails: it may still hand back the started container.
	defer func() {
		if pg != nil {
			_ = pg.Terminate(ctx)
		}
	}()
	if err != nil {
		log.Printf("failed to start postgres: %v", err)
		return 1
	}
	if adminURL, err = pg.ConnectionString(ctx, "sslmode=disable"); err != nil {
		log.Printf("failed to get the postgres connection string: %v", err)
		return 1
	}
	return m.Run()
}

var dbCounter atomic.Int64

// newDB returns a migrated database of the test's own with the reference specifications loaded, opened the way production does.
func newDB(t *testing.T) *gorm.DB {
	t.Helper()
	name := fmt.Sprintf("publisher_%d_%d", dbCounter.Add(1), time.Now().UnixNano())
	admin, err := gorm.Open(gormPostgres.Open(adminURL), &gorm.Config{})
	require.NoError(t, err)
	adminSQL, err := admin.DB()
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)").Error
		_ = adminSQL.Close()
	})
	require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
	url := strings.Replace(adminURL, "/admin_db?", "/"+name+"?", 1)
	require.NoError(t, repository.Migrate(url))
	db, err := gorm.Open(gormPostgres.Open(url), repository.GormConfig())
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	// The migrations seed nothing: load the reference specifications as the operator seed does, then
	// empty the audit log so a test sees only its own writes.
	seed, err := os.ReadFile("../../../../../scripts/seed/service-specs.sql")
	require.NoError(t, err)
	require.NoError(t, db.Exec(string(seed)).Error)
	require.NoError(t, db.Exec(`DELETE FROM audit.logged_actions`).Error)
	return db
}
