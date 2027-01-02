package postgres_test

import (
	"context"
	"database/sql"
	neturl "net/url"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/qualification/internal/core/domain"
	"tmf/services/qualification/internal/infrastructure/postgres"
)

// seedSession stores a session whose expires_at is `ago` before the database's clock (negative:
// in the future) and returns its id. Street "Secret Street" is what the audit must not keep.
func seedSession(t *testing.T, db *sql.DB, customer string, ago time.Duration) string {
	t.Helper()
	s := &domain.QualificationSession{
		CustomerID: customer,
		Address:    domain.Address{Street: "Secret Street"},
		Status:     "Qualified",
		ExpiresAt:  time.Now().UTC().Add(time.Hour),
	}
	id := create(t, db, postgres.NewSessionRepository(db), s)
	_, err := db.Exec(`UPDATE qualification_sessions SET expires_at = (now() AT TIME ZONE 'UTC') - make_interval(secs => $1) WHERE id = $2`, ago.Seconds(), id)
	require.NoError(t, err)
	return id
}

func exists(t *testing.T, db *sql.DB, id string) bool {
	t.Helper()
	return count(t, db, `SELECT count(*) FROM qualification_sessions WHERE id = $1`, id) == 1
}

func TestSessionPruner_DeletesOnlySessionsExpiredLongerAgoThanTheGrace(t *testing.T) {
	db, _ := startPG(t)
	ctx := context.Background()
	customer := uuid.NewString()
	longGone := seedSession(t, db, customer, 3*time.Hour)
	anonymous := seedSession(t, db, "", 2*time.Hour)
	justPast := seedSession(t, db, "", time.Hour+time.Minute)
	inGrace := seedSession(t, db, customer, time.Hour-time.Minute) // expired, inside the grace period
	live := seedSession(t, db, customer, -time.Hour)

	pruner := postgres.NewSessionPruner(postgres.NewTxManager(db), time.Hour, 2) // two per transaction: three batches' worth
	n, err := pruner.Prune(ctx)

	require.NoError(t, err)
	assert.EqualValues(t, 3, n)
	for _, id := range []string{longGone, anonymous, justPast} {
		assert.False(t, exists(t, db, id), "session %s is past expiry + grace", id)
	}
	for _, id := range []string{inGrace, live} {
		assert.True(t, exists(t, db, id), "session %s is within expiry + grace", id)
	}

	again, err := pruner.Prune(ctx)
	require.NoError(t, err)
	assert.Zero(t, again, "idempotent: a second run finds nothing")
}

func TestSessionPruner_AGraceBoundaryAtTheSecond(t *testing.T) {
	db, _ := startPG(t)
	old := seedSession(t, db, "", time.Hour+2*time.Second)
	fresh := seedSession(t, db, "", time.Hour-30*time.Second)

	n, err := postgres.NewSessionPruner(postgres.NewTxManager(db), time.Hour, postgres.DefaultPruneBatch).Prune(context.Background())

	require.NoError(t, err)
	assert.EqualValues(t, 1, n)
	assert.False(t, exists(t, db, old))
	assert.True(t, exists(t, db, fresh))
}

func TestSessionPruner_RedactsTheAuditCopiesAndActsAsTheSystem(t *testing.T) {
	db, _ := startPG(t)
	customer := uuid.NewString()
	gone := seedSession(t, db, "", 2*time.Hour)
	goneOfCustomer := seedSession(t, db, customer, 2*time.Hour)
	kept := seedSession(t, db, "", -time.Hour)
	require.Positive(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data::text LIKE '%Secret Street%'`), "the audit holds the street before the prune")

	n, err := postgres.NewSessionPruner(postgres.NewTxManager(db), time.Hour, postgres.DefaultPruneBatch).Prune(context.Background())

	require.NoError(t, err)
	require.EqualValues(t, 2, n)
	for _, id := range []string{gone, goneOfCustomer} {
		assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'qualification_sessions' AND (original_data->>'id' = $1 OR new_data->>'id' = $1)`, id),
			"no audit row names the deleted session by its id: it became a tombstone")
	}
	// Nothing of the deleted sessions but the whitelist: the street and the customer are gone from
	// every audit row that is not the kept session's.
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions
		WHERE table_name = 'qualification_sessions' AND COALESCE(new_data->>'id', original_data->>'id') <> $1
		  AND (original_data::text LIKE '%Secret Street%' OR new_data::text LIKE '%Secret Street%' OR original_data::text LIKE $2 OR new_data::text LIKE $2 OR query IS NOT NULL)`,
		kept, "%"+customer+"%"))
	assert.Positive(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'qualification_sessions' AND action = 'I' AND new_data->>'redacted' = 'true' AND new_data->>'id' LIKE 'erased-%' AND new_data->>'status' = 'Qualified' AND new_data->>'address' IS NULL AND new_data->>'customer_id' IS NULL`))
	assert.EqualValues(t, 2, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'qualification_sessions' AND action = 'D' AND original_data->>'redacted' = 'true' AND user_name = $1`, postgres.SystemUser),
		"the delete is audited as system.qualification")
	assert.Positive(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'qualification_sessions' AND new_data->>'id' = $1 AND new_data->>'redacted' IS NULL`, kept),
		"the audit copies of a session that is kept are not touched")
}

func TestSessionPruner_AFailingDeleteRollsBackAndIsReported(t *testing.T) {
	ctx := context.Background()
	t.Run("statement fails", func(t *testing.T) {
		db, _ := startPG(t)
		id := seedSession(t, db, "", 2*time.Hour)
		_, err := db.Exec(`ALTER TABLE qualification_sessions RENAME COLUMN expires_at TO expires`)
		require.NoError(t, err)

		n, err := postgres.NewSessionPruner(postgres.NewTxManager(db), time.Hour, 10).Prune(ctx)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "db prune sessions failed")
		assert.Zero(t, n)
		assert.True(t, exists(t, db, id))
	})
	t.Run("the audit redaction fails: the delete is rolled back with it", func(t *testing.T) {
		db, _ := startPG(t)
		id := seedSession(t, db, "", 2*time.Hour)
		_, err := db.Exec(`DROP FUNCTION audit.redact_sessions(text[], text[])`)
		require.NoError(t, err)

		n, err := postgres.NewSessionPruner(postgres.NewTxManager(db), time.Hour, 10).Prune(ctx)

		require.Error(t, err)
		assert.Zero(t, n)
		assert.True(t, exists(t, db, id), "a session is never deleted with its audit copy left unredacted")
	})
	t.Run("the database is gone", func(t *testing.T) {
		db, _ := startPG(t)
		require.NoError(t, db.Close())
		_, err := postgres.NewSessionPruner(postgres.NewTxManager(db), time.Hour, 10).Prune(ctx)
		require.Error(t, err)
	})
}

// The read filter and the pruner share the database clock: Get refuses a session past its expiry
// with ErrSessionExpired (also within the grace period), serves a live one, and reports a deleted
// one as not found.
func TestSessionRepository_GetRefusesAnExpiredSessionByTheDatabaseClock(t *testing.T) {
	db, _ := startPG(t)
	ctx := context.Background()
	repo := postgres.NewSessionRepository(db)
	expired := seedSession(t, db, "", 2*time.Second)
	live := seedSession(t, db, "", -time.Hour)

	_, err := repo.Get(ctx, expired)
	assert.ErrorIs(t, err, domain.ErrSessionExpired)
	got, err := repo.Get(ctx, live)
	require.NoError(t, err)
	assert.Equal(t, live, got.ID)

	// The pruner deletes what the read filter refused, once the grace period has passed.
	n, err := postgres.NewSessionPruner(postgres.NewTxManager(db), time.Second, 10).Prune(ctx)
	require.NoError(t, err)
	assert.EqualValues(t, 1, n)
	_, err = repo.Get(ctx, expired)
	assert.ErrorIs(t, err, domain.ErrSessionNotFound)
}

// The batch writes through WriteTx: without a transaction in the context it is refused, and
// nothing is deleted.
func TestSessionPruner_AStatementOutsideRunIsRefused(t *testing.T) {
	db, _ := startPG(t)
	id := seedSession(t, db, "", 2*time.Hour)

	_, err := postgres.NewSessionPruner(postgres.NewTxManager(db), time.Hour, 10).PruneOn(context.Background())

	assert.ErrorIs(t, err, postgres.ErrNoTransaction)
	assert.True(t, exists(t, db, id))
}

// Expiry is judged by the database in UTC whatever the connection's TimeZone is: a session
// connection in America/New_York (UTC-5/-4) or Asia/Tokyo (UTC+9) refuses and prunes exactly the
// sessions a UTC one does. The rows are seeded on the UTC connection, so a query that compared
// expires_at with now() as local time would be off by the zone's offset and be caught here.
func TestSessionExpiry_IsUnchangedUnderANonUTCSessionTimeZone(t *testing.T) {
	for _, zone := range []string{"America/New_York", "Asia/Tokyo"} {
		t.Run(zone, func(t *testing.T) {
			db, url := startPG(t)
			ctx := context.Background()
			zoned, err := sql.Open("postgres", url+"&options="+neturl.QueryEscape("-c TimeZone="+zone))
			require.NoError(t, err)
			t.Cleanup(func() { _ = zoned.Close() })
			var got string
			require.NoError(t, zoned.QueryRow(`SHOW TimeZone`).Scan(&got))
			require.Equal(t, zone, got, "the connection really runs in the zone")

			expired := seedSession(t, db, "", 2*time.Hour)
			inGrace := seedSession(t, db, "", 30*time.Minute)
			live := seedSession(t, db, "", -30*time.Minute)

			repo := postgres.NewSessionRepository(zoned)
			_, err = repo.Get(ctx, expired)
			assert.ErrorIs(t, err, domain.ErrSessionExpired)
			_, err = repo.Get(ctx, inGrace)
			assert.ErrorIs(t, err, domain.ErrSessionExpired)
			_, err = repo.Get(ctx, live)
			require.NoError(t, err, "a live session is served, not refused")
			found, err := repo.FindExpired(ctx)
			require.NoError(t, err)
			require.Len(t, found, 2)

			n, err := postgres.NewSessionPruner(postgres.NewTxManager(zoned), time.Hour, 10).Prune(ctx)
			require.NoError(t, err)
			assert.EqualValues(t, 1, n, "only the session past expiry + grace is deleted")
			assert.False(t, exists(t, db, expired))
			assert.True(t, exists(t, db, inGrace))
			assert.True(t, exists(t, db, live))
		})
	}
}
