package repository_test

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
	adminURL, err = pg.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		log.Printf("failed to get the postgres connection string: %v", err)
		return 1
	}
	return m.Run()
}

var dbCounter atomic.Int64

// newDatabaseURL creates an empty, uniquely named database and returns its URL; it is dropped
// when the test ends.
func newDatabaseURL(t *testing.T) string {
	t.Helper()
	name := fmt.Sprintf("catalog_%d_%d", dbCounter.Add(1), time.Now().UnixNano())
	admin, err := gorm.Open(gormPostgres.Open(adminURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := admin.DB()
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)").Error
		_ = sqlDB.Close()
	})
	require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
	return strings.Replace(adminURL, "/admin_db?", "/"+name+"?", 1)
}

// openDB opens url the way production does (TranslateError on).
func openDB(t *testing.T, url string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(gormPostgres.Open(url), &gorm.Config{TranslateError: true})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

// referenceSpecs is the operator seed (scripts/seed/seed-reference-data.sh service-specs).
const referenceSpecs = "../../../../../scripts/seed/service-specs.sql"

// loadReferenceSpecs runs the operator seed on db, as seed-reference-data.sh does.
func loadReferenceSpecs(t *testing.T, db *gorm.DB) {
	t.Helper()
	sql, err := os.ReadFile(referenceSpecs)
	require.NoError(t, err)
	require.NoError(t, db.Exec(string(sql)).Error)
}

// newEmptyDB returns a database migrated to the newest version: the schema alone, no row.
func newEmptyDB(t *testing.T) *gorm.DB {
	t.Helper()
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	return openDB(t, url)
}

// newDB returns a migrated database with the reference data an operator loads (the three
// specifications) and the offering links scripts/seed/seed-catalog.sh makes (the offering ids of
// the fixture stand in for the generated ones). The audit log is emptied afterwards, so a test
// sees only its own writes.
func newDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := newEmptyDB(t)
	loadReferenceSpecs(t, db)
	require.NoError(t, db.Exec(`INSERT INTO service_specification_offerings (offering_id, spec_id, position)
		VALUES ('PO_FIBER_1G_BUNDLE', 'CFS_HSI', 0), ('PO_FIBER_SERVICE', 'CFS_HSI', 1), ('PO_WIFI6_ROUTER', 'RFS_CPE', 0)`).Error)
	require.NoError(t, db.Exec(`DELETE FROM audit.logged_actions`).Error)
	return db
}
