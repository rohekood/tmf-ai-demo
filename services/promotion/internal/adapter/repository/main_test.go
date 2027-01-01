package repository_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/api/types/network"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/containertest"
	"tmf/services/promotion/internal/adapter/repository"
)

// adminURL is the test Postgres, set by TestMain; every test gets a database of its own on it.
var adminURL string

func TestMain(m *testing.M) {
	os.Exit(containertest.Run(m, func(ctx context.Context, s *containertest.Session) (err error) {
		adminURL, err = s.Postgres(ctx, "admin_db", "postgres", "password", readyWhenQueryable())
		return err
	}))
}

// readyWhenQueryable: ready means a query over the published port succeeds (the initial throw-away
// server only listens on a unix socket, and the host mapping can lag the log line), polled until
// the timeout.
func readyWhenQueryable() testcontainers.ContainerCustomizer {
	return testcontainers.WithWaitStrategy(
		wait.ForSQL("5432/tcp", "pgx", func(host string, port network.Port) string {
			return fmt.Sprintf("postgres://postgres:password@%s:%s/admin_db?sslmode=disable", host, port.Port())
		}).WithStartupTimeout(60 * time.Second).WithPollInterval(250 * time.Millisecond))
}

var dbCounter atomic.Int64

// newDatabaseURL creates an empty, uniquely named database and returns its URL; it is dropped
// when the test ends.
func newDatabaseURL(t *testing.T) string {
	t.Helper()
	name := fmt.Sprintf("promotion_%d_%d", dbCounter.Add(1), time.Now().UnixNano())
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
	db, err := gorm.Open(gormPostgres.Open(url), repository.GormConfig())
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

// newEmptyDB returns a database migrated to the newest version: the schema alone, no row.
func newEmptyDB(t *testing.T) *gorm.DB {
	t.Helper()
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	return openDB(t, url)
}

// newDB is a migrated, empty database with a clean audit log.
func newDB(t *testing.T) *gorm.DB { return newEmptyDB(t) }
