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
	require.NoError(t, repository.Steps(url, -8))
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
	require.NoError(t, repository.Steps(url, -4))
	assert.Error(t, db.Exec("SELECT 1 FROM order_slas").Error, "000005 down drops the table and its audit trigger")
	require.NoError(t, repository.Migrate(url))
	assert.NoError(t, db.Exec("SELECT 1 FROM order_slas").Error)
}

func TestMigrate_TheOrderFollowUpsGoAwayOnDownAndKeepWhatTheOldSchemaCanHold(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	db := openDB(t, url)
	insert := func(status, customer, closed string) error {
		// Only a tombstone (closed when placed) carries the marker the 000007 down looks at.
		return db.Exec(`INSERT INTO order_slas (id, order_id, customer_id, status, placed_at, due_at, closed_at, tombstone)
			VALUES (gen_random_uuid(), gen_random_uuid(), ?, ?, now() - interval '1 hour', now() - interval '1 hour',
			        CASE ? WHEN 'at placement' THEN now() - interval '1 hour' WHEN 'later' THEN now() END, ? = 'at placement')`,
			customer, status, closed, closed).Error
	}
	require.NoError(t, insert("pending", "org-1", ""))
	require.NoError(t, insert("not_b2b", "", "later"))
	require.NoError(t, insert("unclassified", "", "later"))
	require.NoError(t, insert("fulfilled", "", "at placement"), "a tombstone: closed when placed")
	require.NoError(t, insert("cancelled", "", "at placement"), "a tombstone")
	require.NoError(t, insert("fulfilled", "", "later"), "a pending row closed by its end event")
	require.NoError(t, insert("cancelled", "", "later"), "a pending row closed by its end event")
	require.NoError(t, insert("fulfilled", "org-1", "later"), "a B2B clock closed")
	require.NoError(t, insert("open", "org-1", ""))
	assert.Error(t, insert("bogus", "org-1", ""), "the status check still holds")
	surviving := func() []string {
		var rows []string
		require.NoError(t, db.Raw(`SELECT status || '/' || customer_id FROM order_slas ORDER BY 1`).Scan(&rows).Error)
		return rows
	}
	assert.Len(t, surviving(), 9)

	require.NoError(t, repository.Steps(url, -3))

	assert.Equal(t, []string{"cancelled/", "fulfilled/", "fulfilled/org-1", "open/org-1"}, surviving(),
		"the rows of the new statuses and the tombstones are dropped, what the old schema accepts stays")
	assert.Error(t, db.Exec("SELECT attempts FROM order_slas").Error)
	assert.Error(t, insert("pending", "org-1", ""))
	require.NoError(t, repository.Migrate(url))
	assert.NoError(t, db.Exec("SELECT attempts, next_attempt_at FROM order_slas").Error)
	assert.Len(t, surviving(), 4, "up again keeps the rows")
	assert.NoError(t, insert("pending", "org-1", ""), "and the new statuses are accepted again")
}

// A pending row closed in the very instant it was placed (a frozen clock) has the timestamps of a
// tombstone. 000007 marks tombstones explicitly and its down moves such a close off the placement
// instant, so the 000006 down (which deletes customer_id = ” AND closed_at = placed_at) keeps it.
func TestMigrate_ARealCloseInThePlacementInstantSurvivesTheRollbackOfATombstoneMarker(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	db := openDB(t, url)
	insert := func(id, status string, tombstone bool) {
		require.NoError(t, db.Exec(`INSERT INTO order_slas (id, order_id, customer_id, status, placed_at, due_at, closed_at, tombstone)
			VALUES (?::uuid, gen_random_uuid(), '', ?, '2026-01-01T10:00:00Z', '2026-01-01T10:00:00Z', '2026-01-01T10:00:00Z', ?)`,
			id, status, tombstone).Error)
	}
	tomb, real := "00000000-0000-0000-0000-000000000001", "00000000-0000-0000-0000-000000000002"
	insert(tomb, "cancelled", true)
	insert(real, "fulfilled", false)

	require.NoError(t, repository.Steps(url, -2))
	var closedGap []int64
	require.NoError(t, db.Raw(`SELECT (extract(epoch FROM closed_at - placed_at) * 1000000)::bigint FROM order_slas ORDER BY id`).Scan(&closedGap).Error)
	assert.Equal(t, []int64{0, 1}, closedGap, "the tombstone is untouched, the real close moved one microsecond")
	assert.Error(t, db.Exec("SELECT tombstone FROM order_slas").Error)

	require.NoError(t, repository.Steps(url, -1))
	var ids []string
	require.NoError(t, db.Raw(`SELECT id::text FROM order_slas`).Scan(&ids).Error)
	assert.Equal(t, []string{real}, ids, "the 000006 down deletes only the tombstone")
}

func TestMigrate_TheTombstoneMarkerIsBackfilledFromTheRowsThatLookLikeOne(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	require.NoError(t, repository.Steps(url, -2))
	db := openDB(t, url)
	insert := func(status, customer, closed string) {
		require.NoError(t, db.Exec(`INSERT INTO order_slas (id, order_id, customer_id, status, placed_at, due_at, closed_at)
			VALUES (gen_random_uuid(), gen_random_uuid(), ?, ?, '2026-01-01T10:00:00Z', '2026-01-01T10:00:00Z',
			        CASE ? WHEN 'at placement' THEN '2026-01-01T10:00:00Z'::timestamptz WHEN 'later' THEN '2026-01-01T11:00:00Z'::timestamptz END)`,
			customer, status, closed).Error)
	}
	insert("cancelled", "", "at placement")
	insert("fulfilled", "", "later")
	insert("fulfilled", "org-1", "later")
	insert("open", "org-1", "")

	require.NoError(t, repository.Migrate(url))

	var marked []string
	require.NoError(t, db.Raw(`SELECT status FROM order_slas WHERE tombstone`).Scan(&marked).Error)
	assert.Equal(t, []string{"cancelled"}, marked)
}

func TestMigrate_TheCompensationAlertSourceIsAcceptedAndItsTicketsGoOnDown(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	db := openDB(t, url)
	insert := func(source, key string) error {
		return db.Exec(`INSERT INTO trouble_tickets (id, name, severity, ticket_type, source, source_key, status)
			VALUES (gen_random_uuid(), 'n', 'major', 't', ?, ?, 'acknowledged')`, source, key).Error
	}
	require.NoError(t, insert("compensationAlert", "compensation:c-1"))
	require.NoError(t, insert("orderHeld", "order:o-1:held"))
	assert.Error(t, insert("bogus", "k"), "the source check still holds")

	require.NoError(t, repository.Steps(url, -1))

	var sources []string
	require.NoError(t, db.Raw(`SELECT source FROM trouble_tickets`).Scan(&sources).Error)
	assert.Equal(t, []string{"orderHeld"}, sources, "the down drops what the older schema cannot hold")
	assert.Error(t, insert("compensationAlert", "compensation:c-2"))
	require.NoError(t, repository.Migrate(url))
	assert.NoError(t, insert("compensationAlert", "compensation:c-2"))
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
