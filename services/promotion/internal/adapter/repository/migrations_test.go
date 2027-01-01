package repository_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/promotion/internal/adapter/repository"
)

func tableNames(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var tables []string
	require.NoError(t, db.Raw(`SELECT table_name FROM information_schema.tables
		WHERE table_schema = 'public' AND table_type = 'BASE TABLE' AND table_name <> 'schema_migrations'
		ORDER BY table_name`).Scan(&tables).Error)
	return tables
}

// Every migration has a working down: the three of them step back to an empty database (no table,
// no audit schema) and up again (docs/architecture/MIGRATIONS.md s.4).
func TestMigrations_StepDownToNothingAndUpAgain(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	db := openDB(t, url)
	assert.Equal(t, []string{"outbox_events", "promotion_actions", "promotion_patterns", "promotions"}, tableNames(t, db))

	require.NoError(t, repository.Steps(url, -1))
	assert.Equal(t, []string{"promotion_actions", "promotion_patterns", "promotions"}, tableNames(t, db), "000003 drops the outbox")

	require.NoError(t, repository.Steps(url, -1))
	var schemas int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM information_schema.schemata WHERE schema_name = 'audit'`).Scan(&schemas).Error)
	assert.Zero(t, schemas, "000002 drops the audit schema")
	var functions int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM pg_proc WHERE proname = 'if_modified_func'`).Scan(&functions).Error)
	assert.Zero(t, functions)

	require.NoError(t, repository.Steps(url, -1))
	assert.Empty(t, tableNames(t, db), "000001 drops every table")

	require.NoError(t, repository.Migrate(url))
	assert.Len(t, tableNames(t, db), 4)
}

// The database refuses what the domain already rejects, so a bug in a use case cannot store it.
func TestSchema_RefusesWhatTheSubsetExcludes(t *testing.T) {
	db := newDB(t)
	insert := func(id, typ, status, start, end string) error {
		return db.Exec(`INSERT INTO promotions (id, name, promotion_type, lifecycle_status, valid_for_start, valid_for_end, last_update)
			VALUES (?, 'n', ?, ?, ?::timestamptz, ?::timestamptz, now())`, id, typ, status, nullable(start), nullable(end)).Error
	}
	require.NoError(t, insert("ok", "Discount", "release", "2027-01-01T00:00:00Z", "2027-02-01T00:00:00Z"))
	require.NoError(t, insert("open", "Discount", "draft", "", ""))
	assert.Error(t, insert("award", "Award", "draft", "", ""), "promotion_type")
	assert.Error(t, insert("status", "Discount", "Active", "", ""), "lifecycle_status")
	assert.Error(t, insert("empty", "Discount", "draft", "2027-01-01T00:00:00Z", "2027-01-01T00:00:00Z"), "end must be after start")
	assert.Error(t, insert("back", "Discount", "draft", "2027-02-01T00:00:00Z", "2027-01-01T00:00:00Z"), "end must be after start")

	assert.Error(t, db.Exec(`INSERT INTO promotion_actions (promotion_id, pattern_position, position, action_type, action_value)
		VALUES ('ok', 0, 0, 'percentage', '5')`).Error, "an action needs its pattern")
	require.NoError(t, db.Exec(`INSERT INTO promotion_patterns (promotion_id, position) VALUES ('ok', 0)`).Error)
	assert.Error(t, db.Exec(`INSERT INTO promotion_actions (promotion_id, pattern_position, position, action_type, action_value)
		VALUES ('ok', 0, 0, 'voucher', '5')`).Error, "action_type")
	assert.NoError(t, db.Exec(`INSERT INTO promotion_actions (promotion_id, pattern_position, position, action_type, action_value)
		VALUES ('ok', 0, 0, 'percentage', '5')`).Error)
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// The outbox exists for the event producer: pending rows are found by the partial index, and the
// status is one of the four the relay knows.
func TestOutboxTable_ShapeAndIndexes(t *testing.T) {
	db := newDB(t)
	require.NoError(t, db.Exec(`INSERT INTO outbox_events (id, routing_key, payload) VALUES (gen_random_uuid(), 'evt.campaign.updated', '{}')`).Error)
	var status string
	var attempts int
	require.NoError(t, db.Raw(`SELECT status FROM outbox_events`).Scan(&status).Error)
	require.NoError(t, db.Raw(`SELECT attempts FROM outbox_events`).Scan(&attempts).Error)
	assert.Equal(t, "PENDING", status)
	assert.Zero(t, attempts)
	assert.Error(t, db.Exec(`INSERT INTO outbox_events (id, routing_key, payload, status) VALUES (gen_random_uuid(), 'k', '{}', 'LOST')`).Error)

	var defs []string
	require.NoError(t, db.Raw(`SELECT indexdef FROM pg_indexes WHERE tablename = 'outbox_events' AND indexname LIKE 'idx_outbox%' ORDER BY indexname`).Scan(&defs).Error)
	require.Len(t, defs, 2)
	assert.Contains(t, defs[0], "'PENDING'", "idx_outbox_events_undelivered: what the relay polls")
	assert.Contains(t, defs[1], "'PUBLISHED'", "idx_outbox_published: what the pruner deletes by age")
}
