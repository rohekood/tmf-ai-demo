package repository_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4/source"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/adapter/repository"
)

func TestMigrate_AppliesAndIsRepeatable(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	require.NoError(t, repository.Migrate(url), "nothing pending is not an error")
}

func TestMigrate_EveryMigrationGoesDownAndUpAgain(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	require.NoError(t, repository.Steps(url, -12))
	require.NoError(t, repository.Migrate(url))
	db := openDB(t, url)
	var n int64
	require.NoError(t, db.Table("service_orders").Count(&n).Error)
	assert.EqualValues(t, 0, n, "the tables are empty again")
}

func TestMigrate_Failures(t *testing.T) {
	t.Run("the embedded migrations cannot be read", func(t *testing.T) {
		restore := repository.SetNewSource(func() (source.Driver, error) { return nil, errors.New("no source") })
		defer restore()
		err := repository.Migrate(newDatabaseURL(t))
		assert.ErrorContains(t, err, "failed to read the embedded migrations")
		assert.Error(t, repository.Steps(newDatabaseURL(t), 1))
	})
	t.Run("the database cannot be reached", func(t *testing.T) {
		err := repository.Migrate("postgres://u:p@127.0.0.1:1/db?sslmode=disable&connect_timeout=1")
		assert.ErrorContains(t, err, "failed to initialize migrations")
		assert.Error(t, repository.Steps("postgres://u:p@127.0.0.1:1/db?sslmode=disable&connect_timeout=1", 1))
	})
	t.Run("a migration fails", func(t *testing.T) {
		url := newDatabaseURL(t)
		require.NoError(t, repository.Migrate(url))
		require.NoError(t, repository.Steps(url, -10))
		// A table the third migration creates is in the way.
		require.NoError(t, openDB(t, url).Exec("CREATE TABLE outbox_events (id int)").Error)
		assert.ErrorContains(t, repository.Migrate(url), "failed to run migrations")
	})
}

// MIGRATIONS.md s.3: DDL that locks sets lock_timeout so a migration fails fast instead of
// stalling every replica's startup. 000009 adds foreign keys to service_orders and
// activation_requests (and its down file drops them).
func TestMigration000009_SetsALockTimeout(t *testing.T) {
	for _, f := range []string{"000009_activation_compensations.up.sql", "000009_activation_compensations.down.sql"} {
		b, err := os.ReadFile(filepath.Join("migrations", f))
		require.NoError(t, err)
		assert.Contains(t, string(b), "SET LOCAL lock_timeout = '5s';", f)
	}
}

// MIGRATIONS.md s.4: a down file that drops data says so on its first line.
func TestMigration000009_DownFileIsMarkedLossy(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("migrations", "000009_activation_compensations.down.sql"))
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(b), "-- LOSSY: "), "a down file that drops data says so (MIGRATIONS.md s.4)")
}
