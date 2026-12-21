package postgres_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"sync"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/qualification/internal/core/domain"
	"tmf/services/qualification/internal/infrastructure/postgres"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/google/uuid"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

// startPG boots a throw-away Postgres with all migrations applied.
func startPG(t *testing.T) (*sql.DB, string) {
	t.Helper()
	ctx := context.Background()
	c, err := tcpostgres.Run(ctx, "postgres:15",
		tcpostgres.WithDatabase("testdb"),
		tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword("password"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(60*time.Second)),
	)
	if err != nil {
		t.Skipf("Skipping integration test (testcontainers error): %v", err)
	}
	t.Cleanup(func() { _ = c.Terminate(ctx) })

	url, err := c.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)

	m, err := migrate.New("file://migrations", url)
	require.NoError(t, err)
	require.NoError(t, m.Up())
	srcErr, dbErr := m.Close()
	require.NoError(t, srcErr)
	require.NoError(t, dbErr)

	db, err := sql.Open("postgres", url)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db, url
}

func newEvent(routingKey string) domain.OutboxEvent {
	return domain.OutboxEvent{
		ID:         uuid.New().String(),
		RoutingKey: routingKey,
		Payload:    json.RawMessage(`{"status":"Qualified"}`),
		Headers:    json.RawMessage(`{"X-Correlation-ID":"corr-1","user":"alice"}`),
		Status:     domain.OutboxStatusPending,
		CreatedAt:  time.Now().UTC(),
	}
}

func newSession() *domain.QualificationSession {
	return &domain.QualificationSession{
		ID:      uuid.New().String(),
		Address: domain.Address{Street: "Main St"},
		Status:  "Qualified",
	}
}

func count(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRow(query, args...).Scan(&n))
	return n
}

func TestSaveResultAtomic(t *testing.T) {
	db, _ := startPG(t)
	ctx := context.Background()
	repo := postgres.NewSessionRepository(db)

	t.Run("commits session and outbox row together", func(t *testing.T) {
		s, e := newSession(), newEvent("evt.qual.checked")
		require.NoError(t, repo.SaveResult(ctx, s, e))

		got, err := repo.Get(ctx, s.ID)
		require.NoError(t, err)
		assert.Equal(t, "Qualified", got.Status)
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM outbox_events WHERE id=$1 AND status='PENDING' AND routing_key='evt.qual.checked'`, e.ID))
	})

	t.Run("redelivery with the same session id and payload is a successful no-op", func(t *testing.T) {
		s, e := newSession(), newEvent("evt.qual.checked")
		require.NoError(t, repo.SaveResult(ctx, s, e))

		again, e2 := newSession(), newEvent("evt.qual.checked")
		again.ID = s.ID
		require.NoError(t, repo.SaveResult(ctx, again, e2))

		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM qualification_sessions WHERE id=$1`, s.ID))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM outbox_events WHERE id=$1`, e.ID))
		assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM outbox_events WHERE id=$1`, e2.ID), "no duplicate event")

		_, err := repo.Create(ctx, again)
		assert.ErrorContains(t, err, "failed to create session", "plain Create still rejects duplicates")
	})

	t.Run("same session id with a different address or customer is a conflict", func(t *testing.T) {
		s, e := newSession(), newEvent("evt.qual.checked")
		s.CustomerID = uuid.New().String()
		require.NoError(t, repo.SaveResult(ctx, s, e))

		otherAddr, e2 := newSession(), newEvent("evt.qual.checked")
		otherAddr.ID, otherAddr.CustomerID = s.ID, s.CustomerID
		otherAddr.Address.Street = "Other St"
		err := repo.SaveResult(ctx, otherAddr, e2)
		assert.ErrorIs(t, err, domain.ErrSessionConflict)

		otherCust, e3 := newSession(), newEvent("evt.qual.checked")
		otherCust.ID = s.ID
		otherCust.CustomerID = uuid.New().String()
		err = repo.SaveResult(ctx, otherCust, e3)
		assert.ErrorIs(t, err, domain.ErrSessionConflict)

		anon, e4 := newSession(), newEvent("evt.qual.checked")
		anon.ID = s.ID
		assert.ErrorIs(t, repo.SaveResult(ctx, anon, e4), domain.ErrSessionConflict, "anonymous vs customer")

		for _, id := range []string{e2.ID, e3.ID, e4.ID} {
			assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM outbox_events WHERE id=$1`, id), "no event for a conflicting command")
		}
	})

	t.Run("a stored address that cannot be decoded is reported", func(t *testing.T) {
		s := newSession()
		_, err := db.Exec(`INSERT INTO qualification_sessions (id, address, qualified_offers, status, created_at, expires_at)
			VALUES ($1, '"junk"', '[]', 'Qualified', now(), now())`, s.ID)
		require.NoError(t, err)
		err = repo.SaveResult(ctx, s, newEvent("evt.qual.checked"))
		assert.ErrorContains(t, err, "failed to unmarshal address")
	})

	t.Run("verifying a session that does not exist fails", func(t *testing.T) {
		err := postgres.VerifySameRequest(ctx, db, newSession())
		assert.ErrorContains(t, err, "failed to load existing session")
	})

	t.Run("event-only save (no session) and defaults", func(t *testing.T) {
		e := domain.OutboxEvent{ID: uuid.New().String(), RoutingKey: "evt.qual.checked", Payload: json.RawMessage(`{}`)}
		require.NoError(t, repo.SaveResult(ctx, nil, e))

		var status, headers string
		require.NoError(t, db.QueryRow(`SELECT status, headers::text FROM outbox_events WHERE id=$1`, e.ID).Scan(&status, &headers))
		assert.Equal(t, domain.OutboxStatusPending, status)
		assert.JSONEq(t, `{}`, headers)
	})

	t.Run("a failing outbox insert rolls the session back (crash between them cannot orphan state)", func(t *testing.T) {
		s := newSession()
		e := newEvent("evt.qual.checked")
		e.Payload = json.RawMessage(`not-json`) // jsonb rejects it

		err := repo.SaveResult(ctx, s, e)
		require.Error(t, err)
		assert.ErrorContains(t, err, "failed to insert outbox event")

		_, err = repo.Get(ctx, s.ID)
		assert.ErrorContains(t, err, "session not found", "session must not survive without its event")
		assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM outbox_events WHERE id=$1`, e.ID))
	})

	t.Run("a failing session insert writes no outbox row", func(t *testing.T) {
		s := newSession()
		s.CustomerID = "not-a-uuid"
		e := newEvent("evt.qual.checked")

		err := repo.SaveResult(ctx, s, e)
		require.Error(t, err)
		assert.ErrorContains(t, err, "failed to create session")
		assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM outbox_events WHERE id=$1`, e.ID))
	})

	t.Run("an unmarshalable session fails before anything is written", func(t *testing.T) {
		s := newSession()
		s.QualifiedOffers = []domain.QualifiedOffer{{Price: domain.Price{Amount: math.NaN()}}}
		e := newEvent("evt.qual.checked")

		_, err := repo.Create(ctx, s)
		assert.ErrorContains(t, err, "failed to marshal qualified offers")
		err = repo.SaveResult(ctx, s, e)
		assert.ErrorContains(t, err, "failed to marshal qualified offers")
		assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM outbox_events WHERE id=$1`, e.ID))
	})

	t.Run("a commit-time failure leaves neither row", func(t *testing.T) {
		_, err := db.Exec(`
			CREATE FUNCTION fail_at_commit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'boom at commit'; END $$;
			CREATE CONSTRAINT TRIGGER fail_commit AFTER INSERT ON outbox_events
				DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION fail_at_commit();`)
		require.NoError(t, err)
		defer func() {
			_, _ = db.Exec(`DROP TRIGGER fail_commit ON outbox_events; DROP FUNCTION fail_at_commit();`)
		}()

		s, e := newSession(), newEvent("evt.qual.checked")
		err = repo.SaveResult(ctx, s, e)
		require.Error(t, err)
		assert.ErrorContains(t, err, "failed to commit transaction")
		_, getErr := repo.Get(ctx, s.ID)
		assert.Error(t, getErr)
		assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM outbox_events WHERE id=$1`, e.ID))
	})

	t.Run("Update rejects unmarshalable offers", func(t *testing.T) {
		s := newSession()
		s.QualifiedOffers = []domain.QualifiedOffer{{Price: domain.Price{Amount: math.NaN()}}}
		assert.ErrorContains(t, repo.Update(ctx, s), "failed to marshal qualified offers")
	})

	t.Run("begin failure", func(t *testing.T) {
		bad, err := sql.Open("postgres", "postgres://user:pass@127.0.0.1:1/bad?sslmode=disable&connect_timeout=1")
		require.NoError(t, err)
		err = postgres.NewSessionRepository(bad).SaveResult(ctx, newSession(), newEvent("x"))
		assert.ErrorContains(t, err, "failed to begin transaction")
	})
}

func TestFindExpiredScanAndIterationErrors(t *testing.T) {
	db, url := startPG(t)
	ctx := context.Background()
	repo := postgres.NewSessionRepository(db)
	past := time.Now().UTC().Add(-time.Hour)

	// A NULL status cannot be scanned into a string.
	_, err := db.Exec(`ALTER TABLE qualification_sessions ALTER COLUMN status DROP NOT NULL`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO qualification_sessions (id, address, qualified_offers, status, created_at, expires_at)
		VALUES ($1, '{}', '[]', NULL, $2, $2)`, uuid.New().String(), past)
	require.NoError(t, err)
	_, err = repo.FindExpired(ctx)
	assert.ErrorContains(t, err, "failed to scan session")
	_, err = db.Exec(`DELETE FROM qualification_sessions`)
	require.NoError(t, err)

	// A row that errors while the server streams results surfaces via rows.Err.
	for i, status := range []string{"ok", "boom"} {
		_, err = db.Exec(`INSERT INTO qualification_sessions (id, address, qualified_offers, status, created_at, expires_at)
			VALUES ($1, '{}', '[]', $2, $3, $3)`, uuid.New().String(), status, past.Add(time.Duration(i)*time.Minute))
		require.NoError(t, err)
	}
	_, err = db.Exec(`
		ALTER TABLE qualification_sessions RENAME TO qs_real;
		CREATE VIEW qualification_sessions AS
			SELECT id, customer_id, address, qualified_offers,
			       (CASE WHEN status = 'boom' THEN (1/(length(status)-4))::text ELSE status END)::varchar AS status,
			       created_at, expires_at
			FROM qs_real;`)
	require.NoError(t, err)
	// Force an index scan so rows stream and the error hits after the first row.
	_, err = db.Exec(`ALTER DATABASE testdb SET enable_sort = off; ALTER DATABASE testdb SET enable_seqscan = off; ALTER DATABASE testdb SET enable_bitmapscan = off`)
	require.NoError(t, err)
	streamDB, err := sql.Open("postgres", url)
	require.NoError(t, err)
	defer func() { _ = streamDB.Close() }()
	_, err = postgres.NewSessionRepository(streamDB).FindExpired(ctx)
	assert.ErrorContains(t, err, "error iterating rows")
}

func TestMigrationOutboxDownUp(t *testing.T) {
	_, url := startPG(t)
	m, err := migrate.New("file://migrations", url)
	require.NoError(t, err)
	defer func() { _, _ = m.Close() }()

	require.NoError(t, m.Steps(-1))
	db, err := sql.Open("postgres", url)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM information_schema.tables WHERE table_name='outbox_events'`))

	require.NoError(t, m.Steps(1))
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM information_schema.tables WHERE table_name='outbox_events'`))
}

type pubCall struct {
	exchange, routingKey string
	body                 json.RawMessage
	correlation, user    any
	authorization        any
}

type fakePublisher struct {
	mu      sync.Mutex
	calls   []pubCall
	failFor string
}

func (f *fakePublisher) Publish(ctx context.Context, exchange, routingKey string, body any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if routingKey == f.failFor {
		return errors.New("broker down")
	}
	raw, _ := json.Marshal(body)
	f.calls = append(f.calls, pubCall{
		exchange: exchange, routingKey: routingKey, body: raw,
		correlation:   ctx.Value(rabbitmq.ContextKeyCorrelationID),
		user:          ctx.Value(rabbitmq.ContextKeyUser),
		authorization: ctx.Value(rabbitmq.Key(rabbitmq.HeaderAuthorization)),
	})
	return nil
}

func (f *fakePublisher) snapshot() []pubCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]pubCall(nil), f.calls...)
}

// blockingPublisher never returns until its context is done.
type blockingPublisher struct{}

func (blockingPublisher) Publish(ctx context.Context, _, _ string, _ any) error {
	<-ctx.Done()
	return ctx.Err()
}

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestOutboxWorker(t *testing.T) {
	db, _ := startPG(t)
	ctx := context.Background()
	repo := postgres.NewSessionRepository(db)

	reset := func() {
		_, err := db.Exec(`DELETE FROM outbox_events`)
		require.NoError(t, err)
	}
	status := func(id string) string {
		var s string
		require.NoError(t, db.QueryRow(`SELECT status FROM outbox_events WHERE id=$1`, id).Scan(&s))
		return s
	}

	t.Run("publishes pending rows and marks them PUBLISHED", func(t *testing.T) {
		reset()
		e := newEvent("evt.qual.checked")
		e.Headers = json.RawMessage(`{"X-Correlation-ID":"corr-1","user":"alice","Authorization":"Bearer leaked"}`)
		require.NoError(t, repo.SaveResult(ctx, nil, e))

		pub := &fakePublisher{}
		w := postgres.NewOutboxWorker(db, pub, "ex.domain.market", quietLogger())
		require.NoError(t, w.ProcessBatch(ctx))

		calls := pub.snapshot()
		require.Len(t, calls, 1)
		assert.Equal(t, "ex.domain.market", calls[0].exchange)
		assert.Equal(t, "evt.qual.checked", calls[0].routingKey)
		assert.JSONEq(t, `{"status":"Qualified"}`, string(calls[0].body))
		assert.Equal(t, "corr-1", calls[0].correlation)
		assert.Equal(t, "alice", calls[0].user)
		assert.Nil(t, calls[0].authorization, "Authorization is never replayed from the outbox")
		assert.Equal(t, domain.OutboxStatusPublished, status(e.ID))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM outbox_events WHERE id=$1 AND processed_at IS NOT NULL`, e.ID))

		// Second pass: nothing left to publish.
		require.NoError(t, w.ProcessBatch(ctx))
		assert.Len(t, pub.snapshot(), 1)
	})

	t.Run("a failed publish leaves the row PENDING for retry", func(t *testing.T) {
		reset()
		e := newEvent("evt.fail")
		require.NoError(t, repo.SaveResult(ctx, nil, e))

		pub := &fakePublisher{failFor: "evt.fail"}
		w := postgres.NewOutboxWorker(db, pub, "ex", quietLogger())
		require.NoError(t, w.ProcessBatch(ctx))
		assert.Equal(t, domain.OutboxStatusPending, status(e.ID))

		pub.failFor = ""
		require.NoError(t, w.ProcessBatch(ctx))
		assert.Equal(t, domain.OutboxStatusPublished, status(e.ID))
	})

	t.Run("a stalled publish is cut off by the per-publish timeout", func(t *testing.T) {
		reset()
		e := newEvent("evt.slow")
		require.NoError(t, repo.SaveResult(ctx, nil, e))

		w := postgres.NewOutboxWorker(db, blockingPublisher{}, "ex", quietLogger())
		w.SetPublishTimeout(50 * time.Millisecond)
		start := time.Now()
		require.NoError(t, w.ProcessBatch(ctx))
		assert.Less(t, time.Since(start), 5*time.Second)
		assert.Equal(t, domain.OutboxStatusPending, status(e.ID), "row stays PENDING for retry")
	})

	t.Run("malformed headers are tolerated", func(t *testing.T) {
		reset()
		e := newEvent("evt.qual.checked")
		e.Headers = json.RawMessage(`[1,2]`)
		require.NoError(t, repo.SaveResult(ctx, nil, e))

		pub := &fakePublisher{}
		require.NoError(t, postgres.NewOutboxWorker(db, pub, "ex", quietLogger()).ProcessBatch(ctx))
		calls := pub.snapshot()
		require.Len(t, calls, 1)
		assert.Nil(t, calls[0].correlation)
	})

	t.Run("rows locked by another worker are skipped (FOR UPDATE SKIP LOCKED)", func(t *testing.T) {
		reset()
		locked, free := newEvent("evt.locked"), newEvent("evt.free")
		locked.CreatedAt = time.Now().UTC().Add(-time.Minute)
		require.NoError(t, repo.SaveResult(ctx, nil, locked))
		require.NoError(t, repo.SaveResult(ctx, nil, free))

		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		_, err = tx.Exec(`SELECT id FROM outbox_events WHERE id=$1 FOR UPDATE`, locked.ID)
		require.NoError(t, err)

		pub := &fakePublisher{}
		done := make(chan error, 1)
		go func() {
			done <- postgres.NewOutboxWorker(db, pub, "ex", quietLogger()).ProcessBatch(ctx)
		}()
		select {
		case err := <-done:
			require.NoError(t, err, "worker must not block on a locked row")
		case <-time.After(10 * time.Second):
			t.Fatal("worker blocked on a locked row")
		}
		require.NoError(t, tx.Rollback())

		calls := pub.snapshot()
		require.Len(t, calls, 1)
		assert.Equal(t, "evt.free", calls[0].routingKey)
		assert.Equal(t, domain.OutboxStatusPending, status(locked.ID))
		assert.Contains(t, postgres.FetchPendingSQL, "FOR UPDATE SKIP LOCKED")
	})

	t.Run("fetch, scan and iteration errors are returned", func(t *testing.T) {
		reset()
		e := newEvent("evt.qual.checked")
		require.NoError(t, repo.SaveResult(ctx, nil, e))
		w := postgres.NewOutboxWorker(db, &fakePublisher{}, "ex", quietLogger())

		w.SetFetchSQL(`SELECT nope FROM outbox_events WHERE status=$1 LIMIT $2`)
		assert.ErrorContains(t, w.ProcessBatch(ctx), "fetch pending outbox events")

		w.SetFetchSQL(`SELECT id, routing_key, NULL::jsonb, headers FROM outbox_events WHERE status=$1 LIMIT $2`)
		assert.ErrorContains(t, w.ProcessBatch(ctx), "scan outbox event")

		require.NoError(t, repo.SaveResult(ctx, nil, newEvent("boom")))
		w.SetFetchSQL(`SELECT id, routing_key, CASE WHEN routing_key='boom' THEN (1/(length(routing_key)-4))::text::jsonb ELSE payload END, headers
			FROM outbox_events WHERE status=$1 ORDER BY created_at LIMIT $2`)
		assert.ErrorContains(t, w.ProcessBatch(ctx), "iterate outbox events")
	})

	t.Run("mark-published and commit failures are returned", func(t *testing.T) {
		reset()
		require.NoError(t, repo.SaveResult(ctx, nil, newEvent("evt.qual.checked")))
		_, err := db.Exec(`
			CREATE FUNCTION fail_update() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no updates'; END $$;
			CREATE TRIGGER fail_update BEFORE UPDATE ON outbox_events FOR EACH ROW EXECUTE FUNCTION fail_update();`)
		require.NoError(t, err)
		w := postgres.NewOutboxWorker(db, &fakePublisher{}, "ex", quietLogger())
		assert.ErrorContains(t, w.ProcessBatch(ctx), "mark outbox event")
		_, err = db.Exec(`DROP TRIGGER fail_update ON outbox_events; DROP FUNCTION fail_update();`)
		require.NoError(t, err)

		_, err = db.Exec(`
			CREATE FUNCTION fail_at_commit2() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'boom at commit'; END $$;
			CREATE CONSTRAINT TRIGGER fail_commit2 AFTER UPDATE ON outbox_events
				DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION fail_at_commit2();`)
		require.NoError(t, err)
		assert.ErrorContains(t, w.ProcessBatch(ctx), "commit outbox transaction")
		_, err = db.Exec(`DROP TRIGGER fail_commit2 ON outbox_events; DROP FUNCTION fail_at_commit2();`)
		require.NoError(t, err)
	})

	t.Run("begin failure", func(t *testing.T) {
		bad, err := sql.Open("postgres", "postgres://user:pass@127.0.0.1:1/bad?sslmode=disable&connect_timeout=1")
		require.NoError(t, err)
		w := postgres.NewOutboxWorker(bad, &fakePublisher{}, "ex", quietLogger())
		assert.ErrorContains(t, w.ProcessBatch(ctx), "begin outbox transaction")
	})

	t.Run("Start polls until cancelled and survives batch errors", func(t *testing.T) {
		reset()
		e := newEvent("evt.qual.checked")
		require.NoError(t, repo.SaveResult(ctx, nil, e))

		pub := &fakePublisher{}
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			postgres.NewOutboxWorker(db, pub, "ex", quietLogger()).Start(runCtx)
			close(done)
		}()
		require.Eventually(t, func() bool { return len(pub.snapshot()) == 1 }, 10*time.Second, 50*time.Millisecond)
		cancel()
		<-done

		bad, err := sql.Open("postgres", "postgres://user:pass@127.0.0.1:1/bad?sslmode=disable&connect_timeout=1")
		require.NoError(t, err)
		errCtx, cancelErr := context.WithTimeout(ctx, 1200*time.Millisecond)
		defer cancelErr()
		postgres.NewOutboxWorker(bad, pub, "ex", quietLogger()).Start(errCtx)
	})
}
