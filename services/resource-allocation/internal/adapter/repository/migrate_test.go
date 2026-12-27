package repository_test

import (
	"context"
	"errors"
	"testing"

	"github.com/golang-migrate/migrate/v4/source"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/resource-allocation/internal/adapter/repository"
	"tmf/services/resource-allocation/internal/core/domain"
)

func TestMigrate_AppliesAndIsRepeatable(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	require.NoError(t, repository.Migrate(url), "nothing pending is not an error")
}

func TestMigrate_EveryMigrationGoesDownAndUpAgain(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	require.NoError(t, repository.Steps(url, -5))
	require.NoError(t, repository.Migrate(url))
	db := openDB(t, url)
	var n int64
	require.NoError(t, db.Table("pool_items").Count(&n).Error)
	assert.Zero(t, n, "the migrations seed no pool: the stock is the inventory's")
	require.NoError(t, db.Table("resource_specifications").Count(&n).Error)
	assert.EqualValues(t, 3, n, "the catalog entries are still seeded")
}

// A database that ran the migrations when they seeded the pools keeps its stock, and its order
// items keep showing the resource they hold, now from the columns migration 000005 adds.
func TestMigrate_AnExistingDatabaseKeepsItsPoolsAndItsOrdersKeepTheirResources(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	require.NoError(t, repository.Steps(url, -1)) // back to 000004
	db := openDB(t, url)
	// The state an old database is in: a seeded pool and an order that holds a port.
	require.NoError(t, db.Exec(`INSERT INTO pool_items (resource_specification_id, value) SELECT 'RS_PORT', 'OLT-01/1/' || n FROM generate_series(1, 8) AS n`).Error)
	require.NoError(t, db.Exec(`INSERT INTO resource_orders (id, external_id, state) VALUES ('11111111-1111-4111-8111-111111111111', 'old', 'completed')`).Error)
	require.NoError(t, db.Exec(`INSERT INTO resource_order_items (id, resource_order_id, position, item_id, action, resource_specification_id, state)
		VALUES ('22222222-2222-4222-8222-222222222222', '11111111-1111-4111-8111-111111111111', 0, '1', 'add', 'RS_PORT', 'completed'),
		       ('33333333-3333-4333-8333-333333333333', '11111111-1111-4111-8111-111111111111', 1, '2', 'add', 'RS_VLAN', 'failed')`).Error)
	require.NoError(t, db.Exec(`UPDATE pool_items SET allocated_item_id = '22222222-2222-4222-8222-222222222222', allocated_at = now() WHERE value = 'OLT-01/1/1'`).Error)
	require.NoError(t, db.Exec(`UPDATE resource_order_items SET pool_item_id = (SELECT id FROM pool_items WHERE value = 'OLT-01/1/1') WHERE item_id = '1'`).Error)

	require.NoError(t, repository.Migrate(url))

	var n int64
	require.NoError(t, db.Table("pool_items").Count(&n).Error)
	assert.EqualValues(t, 8, n, "the stock stays")
	got, err := repository.NewRepo(db).FindOrder(context.Background(), domain.OrderRef{ExternalID: "old"}, false)
	require.NoError(t, err)
	require.Len(t, got.Items, 2)
	require.NotNil(t, got.Items[0].Resource)
	assert.Equal(t, "OLT-01/1/1", got.Items[0].Resource.Value)
	assert.NotEmpty(t, got.Items[0].Resource.ID)
	assert.Nil(t, got.Items[1].Resource, "an item that held nothing still holds nothing")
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
		require.NoError(t, repository.Steps(url, -3))
		// A table the third migration creates is in the way.
		require.NoError(t, openDB(t, url).Exec("CREATE TABLE outbox_events (id int)").Error)
		assert.ErrorContains(t, repository.Migrate(url), "failed to run migrations")
	})
}
