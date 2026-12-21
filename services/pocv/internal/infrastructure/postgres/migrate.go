// Package postgres owns the pocv database schema: the SQL migrations are
// embedded in the binary and applied with golang-migrate at startup
// (docs/architecture/POSTGRES_STANDARDS.md s.1).
package postgres

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres" // registers the postgres:// driver
	"github.com/golang-migrate/migrate/v4/source/iofs"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// Migrate applies every pending migration to the database at dbURL (a
// postgres:// URL). The migrations are idempotent over the tables the former
// gorm AutoMigrate created, so an existing database is adopted without a
// manual baseline. If a previous run failed half-way, golang-migrate marks the
// version dirty and Migrate returns that error until an operator fixes the
// schema and clears the flag (migrate force), see services/pocv/docs/ARCHITECTURE.md.
func Migrate(dbURL string) error {
	return migrateFrom(migrationsFS, "migrations", dbURL)
}

func migrateFrom(fsys fs.FS, dir, dbURL string) error {
	src, err := iofs.New(fsys, dir)
	if err != nil {
		return fmt.Errorf("open migrations: %w", err)
	}
	m, err := migrate.NewWithSourceInstance("iofs", src, dbURL)
	if err != nil {
		return fmt.Errorf("create migrator: %w", err)
	}
	defer func() { _, _ = m.Close() }()

	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return fmt.Errorf("apply migrations: %w", err)
	}
	return nil
}
