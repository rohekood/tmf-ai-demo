package repository

import (
	"embed"
	"errors"
	"fmt"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres" // the postgres:// driver
	"github.com/golang-migrate/migrate/v4/source"
	"github.com/golang-migrate/migrate/v4/source/iofs"
)

// The migrations travel inside the binary, so the container image needs no extra files and the
// tests apply exactly what production does.
//
//go:embed migrations/*.sql
var migrationFiles embed.FS

// newSource opens the embedded migrations; a variable so a test can make it fail.
var newSource = func() (source.Driver, error) { return iofs.New(migrationFiles, "migrations") }

// Migrate applies every pending migration to the database at dsn.
func Migrate(dsn string) error {
	src, err := newSource()
	if err != nil {
		return fmt.Errorf("failed to read the embedded migrations: %w", err)
	}
	m, err := migrate.NewWithSourceInstance("iofs", src, dsn)
	if err != nil {
		return fmt.Errorf("failed to initialize migrations: %w", err)
	}
	defer func() { _, _ = m.Close() }()
	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return fmt.Errorf("failed to run migrations: %w", err)
	}
	return nil
}
