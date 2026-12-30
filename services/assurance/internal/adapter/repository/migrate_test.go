package repository_test

import (
	"errors"
	"testing"

	"github.com/golang-migrate/migrate/v4/source"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/assurance/internal/adapter/repository"
)

func TestMigrate_AppliesAndIsRepeatable(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	require.NoError(t, repository.Migrate(url), "nothing pending is not an error")
}

func TestMigrate_EveryMigrationGoesDownAndUpAgain(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	require.NoError(t, repository.Steps(url, -6))
	require.NoError(t, repository.Migrate(url))
	db := openDB(t, url)
	var n int64
	require.NoError(t, db.Table("trouble_tickets").Count(&n).Error)
	assert.EqualValues(t, 0, n, "the tables are empty again")
	require.NoError(t, db.Table("order_slas").Count(&n).Error)
	assert.EqualValues(t, 0, n)
}

func TestMigrate_TheOrderClockTableGoesAwayOnDown(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	db := openDB(t, url)
	require.NoError(t, db.Exec("SELECT 1 FROM order_slas").Error)
	require.NoError(t, repository.Steps(url, -2))
	assert.Error(t, db.Exec("SELECT 1 FROM order_slas").Error, "000005 down drops the table and its audit trigger")
	require.NoError(t, repository.Migrate(url))
	assert.NoError(t, db.Exec("SELECT 1 FROM order_slas").Error)
}

func TestMigrate_TheOrderFollowUpsGoAwayOnDownAndKeepWhatTheOldSchemaCanHold(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	db := openDB(t, url)
	insert := func(status, customer string) error {
		return db.Exec(`INSERT INTO order_slas (id, order_id, customer_id, status, placed_at, due_at)
			VALUES (gen_random_uuid(), gen_random_uuid(), ?, ?, now(), now())`, customer, status).Error
	}
	require.NoError(t, insert("pending", "org-1"))
	require.NoError(t, insert("not_b2b", "cust-1"))
	require.NoError(t, insert("unclassified", "ghost"))
	require.NoError(t, insert("fulfilled", ""), "a tombstone")
	require.NoError(t, insert("open", "org-1"))
	assert.Error(t, insert("bogus", "org-1"), "the status check still holds")

	require.NoError(t, repository.Steps(url, -1))

	var statuses []string
	require.NoError(t, db.Table("order_slas").Pluck("status", &statuses).Error)
	assert.Equal(t, []string{"open"}, statuses, "rows the old schema cannot hold are dropped")
	assert.Error(t, db.Exec("SELECT attempts FROM order_slas").Error)
	assert.Error(t, insert("pending", "org-1"))
	require.NoError(t, repository.Migrate(url))
	assert.NoError(t, db.Exec("SELECT attempts, next_attempt_at FROM order_slas").Error)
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
		require.NoError(t, repository.Steps(url, -4))
		// A table the third migration creates is in the way.
		require.NoError(t, openDB(t, url).Exec("CREATE TABLE outbox_events (id int)").Error)
		assert.ErrorContains(t, repository.Migrate(url), "failed to run migrations")
	})
}
