package repository_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4/source"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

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
	require.NoError(t, repository.Steps(url, -8))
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
	require.NoError(t, repository.Steps(url, -4)) // back to 000004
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

const (
	orderA = "11111111-1111-4111-8111-111111111111"
	itemA1 = "22222222-2222-4222-8222-222222222221"
	itemA2 = "22222222-2222-4222-8222-222222222222"
)

// seedOrderBeforeRelease stores, at version 000005, an order in the given state with two items.
func seedOrderBeforeRelease(t *testing.T, db *gorm.DB, orderState, item1State, item2State string) {
	t.Helper()
	require.NoError(t, db.Exec(`INSERT INTO resource_orders (id, external_id, state, cancellation_reason, updated_at, cancelled_at)
		VALUES (?, 'old', ?, CASE WHEN ? = 'cancelled' THEN 'moved' ELSE '' END, '2026-12-01T10:00:00Z',
		        CASE WHEN ? = 'cancelled' THEN '2026-12-02T10:00:00Z'::timestamptz END)`, orderA, orderState, orderState, orderState).Error)
	require.NoError(t, db.Exec(`INSERT INTO resource_order_items (id, resource_order_id, position, item_id, action, resource_specification_id, state)
		VALUES (?, ?, 0, '1', 'add', 'RS_PORT', ?), (?, ?, 1, '2', 'add', 'RS_VLAN', ?)`,
		itemA1, orderA, item1State, itemA2, orderA, item2State).Error)
}

// The items cancelled with their order were cancelled when it was, for the reason it was.
func TestMigrate_ItemReleaseBackfillsTheItemsOfACancelledOrder(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	require.NoError(t, repository.Steps(url, -3)) // back to 000005
	db := openDB(t, url)
	seedOrderBeforeRelease(t, db, "cancelled", "cancelled", "cancelled")
	require.NoError(t, db.Exec(`INSERT INTO resource_orders (id, external_id, state) VALUES ('33333333-3333-4333-8333-333333333333', 'live', 'completed')`).Error)
	require.NoError(t, db.Exec(`INSERT INTO resource_order_items (id, resource_order_id, position, item_id, action, resource_specification_id, state)
		VALUES ('44444444-4444-4444-8444-444444444444', '33333333-3333-4333-8333-333333333333', 0, '1', 'add', 'RS_PORT', 'completed')`).Error)

	require.NoError(t, repository.Migrate(url))

	got, err := repository.NewRepo(db).FindOrder(context.Background(), domain.OrderRef{ExternalID: "old"}, false)
	require.NoError(t, err)
	for _, it := range got.Items {
		require.NotNil(t, it.CancelledAt)
		assert.Equal(t, time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC), *it.CancelledAt)
		assert.Equal(t, "moved", it.CancellationReason)
	}
	live, err := repository.NewRepo(db).FindOrder(context.Background(), domain.OrderRef{ExternalID: "live"}, false)
	require.NoError(t, err)
	assert.Nil(t, live.Items[0].CancelledAt, "an item that holds its resource has no cancellation")
	assert.Empty(t, live.Items[0].CancellationReason)
}

// A cancelled order that has no cancellation date falls back to the date it was last updated.
func TestMigrate_ItemReleaseBackfillUsesTheUpdateDateWithoutACancellationDate(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	require.NoError(t, repository.Steps(url, -3))
	db := openDB(t, url)
	seedOrderBeforeRelease(t, db, "cancelled", "cancelled", "cancelled")
	require.NoError(t, db.Exec(`UPDATE resource_orders SET cancelled_at = NULL`).Error)

	require.NoError(t, repository.Migrate(url))

	got, err := repository.NewRepo(db).FindOrder(context.Background(), domain.OrderRef{ExternalID: "old"}, false)
	require.NoError(t, err)
	assert.Equal(t, time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), *got.Items[0].CancelledAt)
}

// The precheck stops the migration on data it cannot explain, leaving the schema as it was.
func TestMigrate_ItemReleasePrecheckRefusesACancelledItemOfALiveOrder(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	require.NoError(t, repository.Steps(url, -3))
	db := openDB(t, url)
	seedOrderBeforeRelease(t, db, "completed", "cancelled", "completed")

	err := repository.Migrate(url)

	require.Error(t, err)
	assert.ErrorContains(t, err, "1 cancelled order item(s) belong to an order that is not cancelled")
	var n int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM information_schema.columns WHERE table_name = 'resource_order_items' AND column_name = 'cancelled_at'`).Scan(&n).Error)
	assert.Zero(t, n, "the failed migration left no column behind")
}

// itemCancelledCheck reads the constraint of migration 000007 and whether it is validated.
func itemCancelledCheck(t *testing.T, db *gorm.DB) (found bool, validated bool) {
	t.Helper()
	var rows []struct{ Convalidated bool }
	require.NoError(t, db.Raw(`SELECT convalidated FROM pg_constraint WHERE conname = 'resource_order_items_cancelled_at_check' AND conrelid = 'resource_order_items'::regclass`).Scan(&rows).Error)
	if len(rows) == 0 {
		return false, false
	}
	return true, rows[0].Convalidated
}

// The contract step: once migrated, an item is cancelled exactly when it has a cancellation date.
// The previous release cancelled items without one: it now fails instead of storing them.
func TestMigrate_ACancelledItemNeedsItsDateAndOnlyACancelledItemHasOne(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	db := openDB(t, url)
	found, validated := itemCancelledCheck(t, db)
	assert.True(t, found, "the constraint exists")
	assert.True(t, validated, "and is validated")
	seedOrderBeforeRelease(t, db, "completed", "completed", "completed")

	err := db.Exec(`UPDATE resource_order_items SET state = 'cancelled' WHERE id = ?`, itemA1).Error
	require.Error(t, err, "what a pod of the previous release does")
	assert.ErrorContains(t, err, "resource_order_items_cancelled_at_check")
	err = db.Exec(`UPDATE resource_order_items SET cancelled_at = now() WHERE id = ?`, itemA2).Error
	require.Error(t, err, "a date on an item that holds its resource")
	assert.ErrorContains(t, err, "resource_order_items_cancelled_at_check")
	require.NoError(t, db.Exec(`UPDATE resource_order_items SET state = 'cancelled', cancelled_at = now() WHERE id = ?`, itemA1).Error)
	var n int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM resource_order_items WHERE state = 'cancelled'`).Scan(&n).Error)
	assert.EqualValues(t, 1, n)
}

// At 000007 the constraint guards every new write but is not validated, so a row the previous
// release stored before it (and that the table scan would refuse) does not stop the migration.
func TestMigrate_TheCancelledCheckIsAddedNotValid(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	require.NoError(t, repository.Steps(url, -2)) // back to 000006, before the constraint
	db := openDB(t, url)
	found, _ := itemCancelledCheck(t, db)
	assert.False(t, found, "000006 has no constraint yet")
	// Only 000007 runs: its own effect is read, 000008's down file is not involved.
	require.NoError(t, repository.Steps(url, 1))
	found, validated := itemCancelledCheck(t, db)
	assert.True(t, found)
	assert.False(t, validated, "000007 adds it NOT VALID, 000008 validates it")
	require.NoError(t, repository.Steps(url, -1)) // back to 000006
	found, _ = itemCancelledCheck(t, db)
	assert.False(t, found, "000007 goes down by dropping it")
	require.NoError(t, repository.Migrate(url))
	_, validated = itemCancelledCheck(t, db)
	assert.True(t, validated)
}

// A previous-release pod stored a cancelled item without a date after 000006 and before 000007:
// the validation backfills it from its order and then succeeds; the rows that were right stay.
func TestMigrate_TheCancelledCheckValidationBackfillsWhatThePreviousReleaseStored(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	require.NoError(t, repository.Steps(url, -2)) // back to 000006
	db := openDB(t, url)
	seedOrderBeforeRelease(t, db, "cancelled", "cancelled", "cancelled")
	require.NoError(t, db.Exec(`UPDATE resource_order_items SET cancelled_at = '2026-12-03T10:00:00Z' WHERE id = ?`, itemA2).Error)
	require.NoError(t, db.Exec(`INSERT INTO resource_orders (id, external_id, state) VALUES ('33333333-3333-4333-8333-333333333333', 'live', 'completed')`).Error)
	require.NoError(t, db.Exec(`INSERT INTO resource_order_items (id, resource_order_id, position, item_id, action, resource_specification_id, state)
		VALUES ('44444444-4444-4444-8444-444444444444', '33333333-3333-4333-8333-333333333333', 0, '1', 'add', 'RS_PORT', 'completed')`).Error)

	require.NoError(t, repository.Migrate(url))

	got, err := repository.NewRepo(db).FindOrder(context.Background(), domain.OrderRef{ExternalID: "old"}, false)
	require.NoError(t, err)
	require.NotNil(t, got.Items[0].CancelledAt)
	assert.Equal(t, time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC), *got.Items[0].CancelledAt, "the date its order was cancelled")
	assert.Equal(t, time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC), *got.Items[1].CancelledAt, "a date already stored is kept")
	live, err := repository.NewRepo(db).FindOrder(context.Background(), domain.OrderRef{ExternalID: "live"}, false)
	require.NoError(t, err)
	assert.Nil(t, live.Items[0].CancelledAt, "an item that holds its resource stays as it was")
	_, validated := itemCancelledCheck(t, db)
	assert.True(t, validated)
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
		require.NoError(t, repository.Steps(url, -6))
		// A table the third migration creates is in the way.
		require.NoError(t, openDB(t, url).Exec("CREATE TABLE outbox_events (id int)").Error)
		assert.ErrorContains(t, repository.Migrate(url), "failed to run migrations")
	})
}
