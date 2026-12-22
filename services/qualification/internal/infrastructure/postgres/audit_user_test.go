package postgres_test

import (
	"context"
	"database/sql"
	"testing"

	"tmf/pkg/rabbitmq"
	"tmf/services/qualification/internal/infrastructure/postgres"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func auditUsers(t *testing.T, db *sql.DB, table, action string) []string {
	t.Helper()
	rows, err := db.Query(`SELECT user_name FROM audit.logged_actions
		WHERE table_name = $1 AND action = $2 ORDER BY action_tstamp_clk`, table, action)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var users []string
	for rows.Next() {
		var u string
		require.NoError(t, rows.Scan(&u))
		users = append(users, u)
	}
	require.NoError(t, rows.Err())
	return users
}

// auditOutbox audits outbox_events too. The service's migrations only trigger the tables that
// existed at 000003 (qualification_sessions), so the outbox writes are made observable here.
func auditOutbox(t *testing.T, db *sql.DB) {
	t.Helper()
	_, err := db.Exec(`CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON outbox_events
		FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func()`)
	require.NoError(t, err)
}

func asUser(user string) context.Context {
	return context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, user)
}

func resetAudit(t *testing.T, db *sql.DB) {
	t.Helper()
	_, err := db.Exec(`TRUNCATE audit.logged_actions`)
	require.NoError(t, err)
}

// GAP-016: every write path of the session repository attributes the row change to the acting
// user carried by ctx, on the transaction that writes.
func TestSessionRepositoryAuditsTheActingUser(t *testing.T) {
	db, _ := startPG(t)
	repo := postgres.NewSessionRepository(db)
	db.SetMaxOpenConns(5)
	auditOutbox(t, db)

	t.Run("Create, Update and Delete", func(t *testing.T) {
		resetAudit(t, db)
		s := newSession()
		_, err := repo.Create(asUser("alice"), s)
		require.NoError(t, err)
		s.Status = "Expired"
		require.NoError(t, repo.Update(asUser("bob"), s))
		require.NoError(t, repo.Delete(asUser("carol"), s.ID))

		assert.Equal(t, []string{"alice"}, auditUsers(t, db, "qualification_sessions", "I"))
		assert.Equal(t, []string{"bob"}, auditUsers(t, db, "qualification_sessions", "U"))
		assert.Equal(t, []string{"carol"}, auditUsers(t, db, "qualification_sessions", "D"))
	})

	t.Run("SaveResult audits the session and the outbox event", func(t *testing.T) {
		resetAudit(t, db)
		require.NoError(t, repo.SaveResult(asUser("alice"), newSession(), newEvent("evt.qual.checked")))
		assert.Equal(t, []string{"alice"}, auditUsers(t, db, "qualification_sessions", "I"))
		assert.Equal(t, []string{"alice"}, auditUsers(t, db, "outbox_events", "I"))
	})

	t.Run("a message without a user is attributed to the system user", func(t *testing.T) {
		resetAudit(t, db)
		_, err := repo.Create(context.Background(), newSession())
		require.NoError(t, err)
		assert.Equal(t, []string{"system.qualification"}, auditUsers(t, db, "qualification_sessions", "I"))
		assert.Equal(t, "system.qualification", postgres.SystemUser)
	})

	t.Run("the user is transaction-local and never leaks to the pooled connection", func(t *testing.T) {
		resetAudit(t, db)
		_, err := repo.Create(asUser("alice"), newSession())
		require.NoError(t, err)
		// A write that bypasses the repository runs on a pooled connection with no user set.
		_, err = db.Exec(`INSERT INTO qualification_sessions (id, address, qualified_offers, status, created_at, expires_at)
			VALUES (gen_random_uuid(), '{}', '[]', 'Qualified', now(), now())`)
		require.NoError(t, err)
		assert.Equal(t, []string{"alice", "postgres"}, auditUsers(t, db, "qualification_sessions", "I"))
	})
}

// The relay is a worker: claim, publish-mark and release are all attributed to the system user,
// whichever user the event was raised for.
func TestOutboxWorkerAuditsTheSystemUser(t *testing.T) {
	db, _ := startPG(t)
	ctx := context.Background()
	repo := postgres.NewSessionRepository(db)
	auditOutbox(t, db)

	published, failed := newEvent("evt.ok"), newEvent("evt.fail")
	require.NoError(t, repo.SaveResult(asUser("alice"), nil, published))
	require.NoError(t, repo.SaveResult(asUser("alice"), nil, failed))
	resetAudit(t, db)

	pub := &fakePublisher{failFor: "evt.fail"}
	require.NoError(t, postgres.NewOutboxWorker(db, pub, "ex", quietLogger()).ProcessBatch(ctx))

	// claim (2 rows) + mark published (1) + release (1), all by the system user.
	assert.Equal(t, []string{"system.qualification", "system.qualification", "system.qualification", "system.qualification"},
		auditUsers(t, db, "outbox_events", "U"))
}

// A transaction whose audit user cannot be set writes nothing: the statement fails before any
// row is changed. set_config is shadowed by a function that raises, found first on search_path.
func TestWritesFailWhenTheAuditUserCannotBeSet(t *testing.T) {
	db, url := startPG(t)
	_, err := db.Exec(`CREATE FUNCTION public.set_config(text, text, boolean) RETURNS text
		LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no audit user'; END $$`)
	require.NoError(t, err)
	_, err = db.Exec(`ALTER DATABASE testdb SET search_path = public, pg_catalog`)
	require.NoError(t, err)
	broken, err := sql.Open("postgres", url)
	require.NoError(t, err)
	t.Cleanup(func() { _ = broken.Close() })

	repo := postgres.NewSessionRepository(broken)
	_, err = repo.Create(context.Background(), newSession())
	assert.ErrorContains(t, err, "failed to set audit user")
	assert.Zero(t, count(t, db, `SELECT count(*) FROM qualification_sessions`))
}

func TestDeleteReportsAStatementFailure(t *testing.T) {
	db, _ := startPG(t)
	_, err := db.Exec(`DROP TABLE qualification_sessions CASCADE`)
	require.NoError(t, err)
	err = postgres.NewSessionRepository(db).Delete(context.Background(), "x")
	assert.ErrorContains(t, err, "failed to delete session")
}
