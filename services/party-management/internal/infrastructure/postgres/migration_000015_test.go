package postgres

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Migration 000015 removes bearer tokens that earlier versions stored in outbox_events.headers
// (GAP-012), for every row status, and keeps the rest of the headers.
func TestMigration000015_StripsStoredAuthorization(t *testing.T) {
	db, m := newMigrationDB(t)
	require.NoError(t, m.Migrate(14))

	insert := func(status, headers string) string {
		id := uuid.NewString()
		if headers == "" {
			require.NoError(t, db.Exec("INSERT INTO outbox_events (id, routing_key, payload, status) VALUES (?, 'k', '{}', ?)", id, status).Error)
			return id
		}
		require.NoError(t, db.Exec("INSERT INTO outbox_events (id, routing_key, payload, headers, status) VALUES (?, 'k', '{}', ?::jsonb, ?)", id, headers, status).Error)
		return id
	}
	pending := insert("PENDING", `{"user":"alice","Authorization":"Bearer secret-1"}`)
	published := insert("PUBLISHED", `{"user":"bob","Authorization":"Bearer secret-2"}`)
	lower := insert("FAILED", `{"authorization":"Bearer secret-3"}`)
	clean := insert("PENDING", `{"user":"carol"}`)
	noHeaders := insert("PENDING", "")

	require.NoError(t, m.Migrate(15))

	assert.JSONEq(t, `{"user":"alice"}`, outboxHeaders(t, db, pending))
	assert.JSONEq(t, `{"user":"bob"}`, outboxHeaders(t, db, published))
	assert.JSONEq(t, `{}`, outboxHeaders(t, db, lower))
	assert.JSONEq(t, `{"user":"carol"}`, outboxHeaders(t, db, clean))
	assert.Equal(t, "<null>", outboxHeaders(t, db, noHeaders))
	var leaked int64
	require.NoError(t, db.Raw("SELECT count(*) FROM outbox_events WHERE headers::text ILIKE '%secret%' OR headers::text ILIKE '%authorization%'").Scan(&leaked).Error)
	assert.Zero(t, leaked)

	// Down is a no-op: stripped tokens are not restored.
	require.NoError(t, m.Migrate(14))
	assert.JSONEq(t, `{"user":"alice"}`, outboxHeaders(t, db, pending))
}

func outboxHeaders(t *testing.T, db *gorm.DB, id string) string {
	t.Helper()
	var h *string
	require.NoError(t, db.Raw("SELECT headers::text FROM outbox_events WHERE id = ?", id).Row().Scan(&h))
	if h == nil {
		return "<null>"
	}
	return *h
}
