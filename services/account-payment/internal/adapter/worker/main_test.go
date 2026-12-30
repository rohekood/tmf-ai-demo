package worker_test

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	pgContainer "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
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
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).WithStartupTimeout(60*time.Second)),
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

// newDB returns a migrated database of the test's own, opened the way production does.
func newDB(t *testing.T) *gorm.DB {
	t.Helper()
	name := fmt.Sprintf("worker_%d_%d", dbCounter.Add(1), time.Now().UnixNano())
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
	m, err := migrate.New("file://../../infrastructure/postgres/migrations", url)
	require.NoError(t, err)
	require.NoError(t, m.Up())
	_, _ = m.Close()
	db, err := gorm.Open(gormPostgres.Open(url), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}
