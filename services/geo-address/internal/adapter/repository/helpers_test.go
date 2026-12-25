package repository_test

import (
	"net/url"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

const migrationsDir = "file://../../infrastructure/postgres/migrations"

func openGorm(t *testing.T, url string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(gormPostgres.Open(url), &gorm.Config{})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

// freshDBURL creates an empty database next to the shared test one, so a test can own its schema
// (and its rows) without disturbing the others.
func freshDBURL(t *testing.T, name string) string {
	t.Helper()
	base := strings.TrimSpace(dbURL)
	admin := openGorm(t, base)
	require.NoError(t, admin.Exec("DROP DATABASE IF EXISTS "+name+" WITH (FORCE)").Error)
	require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
	// Registered before the caller's own cleanups, so it runs after them (t.Cleanup is LIFO).
	t.Cleanup(func() { _ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)").Error })

	u, err := url.Parse(base)
	require.NoError(t, err)
	u.Path = "/" + name
	return u.String()
}

// migratedDB returns a connection to a fresh database with every migration applied.
func migratedDB(t *testing.T, name string) *gorm.DB {
	t.Helper()
	u := freshDBURL(t, name)
	m, err := migrate.New(migrationsDir, u)
	require.NoError(t, err)
	require.NoError(t, m.Up())
	_, _ = m.Close()
	return openGorm(t, u)
}
