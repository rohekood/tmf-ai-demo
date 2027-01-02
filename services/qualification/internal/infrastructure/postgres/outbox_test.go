package postgres_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	neturl "net/url"
	"sync"
	"sync/atomic"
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
	return startPGAt(t, 0)
}

// sharedPG is one Postgres container for the whole package run: the tests used to boot one each,
// which exceeded the timeout on a loaded machine. Each startPGAt call gets its own database,
// cloned from a template with the migrations applied up to the wanted version, so tests stay
// isolated from each other (audit rows, outbox, sessions) and nothing else changes for them.
var sharedPG struct {
	mu        sync.Mutex
	container *tcpostgres.PostgresContainer
	baseURL   string
	err       error
	templates map[uint]string // migration version (0: all) -> template database name
	next      int
}

// terminateSharedPG stops the shared container; TestMain calls it after the run.
func terminateSharedPG() {
	sharedPG.mu.Lock()
	defer sharedPG.mu.Unlock()
	if sharedPG.container != nil {
		_ = sharedPG.container.Terminate(context.Background())
		sharedPG.container = nil
	}
}

// withDatabase returns connURL pointed at the database name.
func withDatabase(t *testing.T, connURL, name string) string {
	t.Helper()
	u, err := neturl.Parse(connURL)
	require.NoError(t, err)
	u.Path = "/" + name
	return u.String()
}

// dbName is the name of the database db is connected to (each test has its own).
func dbName(t *testing.T, db *sql.DB) string {
	t.Helper()
	var name string
	require.NoError(t, db.QueryRow(`SELECT current_database()`).Scan(&name))
	return name
}

func adminExec(t *testing.T, query string) {
	t.Helper()
	admin, err := sql.Open("postgres", sharedPG.baseURL)
	require.NoError(t, err)
	defer func() { _ = admin.Close() }()
	_, err = admin.Exec(query)
	require.NoError(t, err)
}

// startPGAt returns a database on the shared Postgres with the migrations applied up to version
// (0: all of them), the state a service was in before a later migration is applied.
func startPGAt(t *testing.T, version uint) (*sql.DB, string) {
	t.Helper()
	ctx := context.Background()
	sharedPG.mu.Lock()
	defer sharedPG.mu.Unlock()
	if sharedPG.container == nil && sharedPG.err == nil {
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
			sharedPG.err = fmt.Errorf("cannot start container (no container runtime?): %w", err)
		} else {
			sharedPG.container = c
			sharedPG.templates = map[uint]string{}
			sharedPG.baseURL, sharedPG.err = c.ConnectionString(ctx, "sslmode=disable")
		}
	}
	if sharedPG.err != nil {
		t.Fatal(sharedPG.err)
	}

	tmpl, ok := sharedPG.templates[version]
	if !ok {
		tmpl = fmt.Sprintf("tmpl_v%d", version)
		adminExec(t, "CREATE DATABASE "+tmpl)
		m, err := migrate.New("file://migrations", withDatabase(t, sharedPG.baseURL, tmpl))
		require.NoError(t, err)
		if version == 0 {
			require.NoError(t, m.Up())
		} else {
			require.NoError(t, m.Migrate(version))
		}
		srcErr, dbErr := m.Close()
		require.NoError(t, srcErr)
		require.NoError(t, dbErr)
		sharedPG.templates[version] = tmpl
	}

	sharedPG.next++
	name := fmt.Sprintf("t%d", sharedPG.next)
	adminExec(t, fmt.Sprintf("CREATE DATABASE %s TEMPLATE %s", name, tmpl))
	t.Cleanup(func() {
		sharedPG.mu.Lock()
		defer sharedPG.mu.Unlock()
		if sharedPG.container != nil {
			adminExec(t, fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", name))
		}
	})

	url := withDatabase(t, sharedPG.baseURL, name)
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
		require.NoError(t, saveResult(db, ctx, s, e))

		got, err := repo.Get(ctx, s.ID)
		require.NoError(t, err)
		assert.Equal(t, "Qualified", got.Status)
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM outbox_events WHERE id=$1 AND status='PENDING' AND routing_key='evt.qual.checked'`, e.ID))
	})

	t.Run("redelivery with the same session id and payload is a successful no-op", func(t *testing.T) {
		s, e := newSession(), newEvent("evt.qual.checked")
		require.NoError(t, saveResult(db, ctx, s, e))

		again, e2 := newSession(), newEvent("evt.qual.checked")
		again.ID = s.ID
		require.NoError(t, saveResult(db, ctx, again, e2))

		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM qualification_sessions WHERE id=$1`, s.ID))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM outbox_events WHERE id=$1`, e.ID))
		assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM outbox_events WHERE id=$1`, e2.ID), "no duplicate event")
	})

	t.Run("same session id with a different address or customer is a conflict", func(t *testing.T) {
		s, e := newSession(), newEvent("evt.qual.checked")
		s.CustomerID = uuid.New().String()
		require.NoError(t, saveResult(db, ctx, s, e))

		otherAddr, e2 := newSession(), newEvent("evt.qual.checked")
		otherAddr.ID, otherAddr.CustomerID = s.ID, s.CustomerID
		otherAddr.Address.Street = "Other St"
		err := saveResult(db, ctx, otherAddr, e2)
		assert.ErrorIs(t, err, domain.ErrSessionConflict)

		otherCust, e3 := newSession(), newEvent("evt.qual.checked")
		otherCust.ID = s.ID
		otherCust.CustomerID = uuid.New().String()
		err = saveResult(db, ctx, otherCust, e3)
		assert.ErrorIs(t, err, domain.ErrSessionConflict)

		anon, e4 := newSession(), newEvent("evt.qual.checked")
		anon.ID = s.ID
		assert.ErrorIs(t, saveResult(db, ctx, anon, e4), domain.ErrSessionConflict, "anonymous vs customer")

		for _, id := range []string{e2.ID, e3.ID, e4.ID} {
			assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM outbox_events WHERE id=$1`, id), "no event for a conflicting command")
		}
	})

	t.Run("a stored address that cannot be decoded is reported", func(t *testing.T) {
		s := newSession()
		_, err := db.Exec(`INSERT INTO qualification_sessions (id, address, qualified_offers, status, created_at, expires_at)
			VALUES ($1, '"junk"', '[]', 'Qualified', now(), now())`, s.ID)
		require.NoError(t, err)
		err = saveResult(db, ctx, s, newEvent("evt.qual.checked"))
		assert.ErrorContains(t, err, "failed to unmarshal address")
	})

	t.Run("verifying a session that does not exist fails", func(t *testing.T) {
		err := postgres.VerifySameRequest(ctx, db, newSession())
		assert.ErrorContains(t, err, "failed to load existing session")
	})

	t.Run("event-only save (no session) and defaults", func(t *testing.T) {
		e := domain.OutboxEvent{ID: uuid.New().String(), RoutingKey: "evt.qual.checked", Payload: json.RawMessage(`{}`)}
		require.NoError(t, saveResult(db, ctx, nil, e))

		var status, headers string
		require.NoError(t, db.QueryRow(`SELECT status, headers::text FROM outbox_events WHERE id=$1`, e.ID).Scan(&status, &headers))
		assert.Equal(t, domain.OutboxStatusPending, status)
		assert.JSONEq(t, `{}`, headers)
	})

	t.Run("a failing outbox insert rolls the session back (crash between them cannot orphan state)", func(t *testing.T) {
		s := newSession()
		e := newEvent("evt.qual.checked")
		e.Payload = json.RawMessage(`not-json`) // jsonb rejects it

		err := saveResult(db, ctx, s, e)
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

		err := saveResult(db, ctx, s, e)
		require.Error(t, err)
		assert.ErrorContains(t, err, "failed to create session")
		assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM outbox_events WHERE id=$1`, e.ID))
	})

	t.Run("an unmarshalable session fails before anything is written", func(t *testing.T) {
		s := newSession()
		s.QualifiedOffers = []domain.QualifiedOffer{{Price: domain.Price{Amount: math.NaN()}}}
		e := newEvent("evt.qual.checked")

		err := runTx(db, ctx, func(ctx context.Context) error {
			_, err := repo.CreateIfAbsent(ctx, s)
			return err
		})
		assert.ErrorContains(t, err, "failed to marshal qualified offers")
		err = saveResult(db, ctx, s, e)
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
		err = saveResult(db, ctx, s, e)
		require.Error(t, err)
		assert.ErrorContains(t, err, "failed to commit transaction")
		_, getErr := repo.Get(ctx, s.ID)
		assert.Error(t, getErr)
		assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM outbox_events WHERE id=$1`, e.ID))
	})

	t.Run("begin failure", func(t *testing.T) {
		bad, err := sql.Open("postgres", "postgres://user:pass@127.0.0.1:1/bad?sslmode=disable&connect_timeout=1")
		require.NoError(t, err)
		err = saveResult(bad, ctx, newSession(), newEvent("x"))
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
	_, err = db.Exec(fmt.Sprintf(`ALTER DATABASE %[1]s SET enable_sort = off; ALTER DATABASE %[1]s SET enable_seqscan = off; ALTER DATABASE %[1]s SET enable_bitmapscan = off`, dbName(t, db)))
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
	db, err := sql.Open("postgres", url)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	hasLease := `SELECT count(*) FROM information_schema.columns WHERE table_name='outbox_events' AND column_name='lease_until'`
	hasTable := `SELECT count(*) FROM information_schema.tables WHERE table_name='outbox_events'`
	hasToken := `SELECT count(*) FROM information_schema.columns WHERE table_name='outbox_events' AND column_name='claim_token'`
	// The erasure migrations (000009, 000010), the session audit redaction (000011) and the audit
	// lookup indexes (000012 to 000015) have their own round trip (erase_test.go): step past them.
	require.NoError(t, m.Steps(-7))
	assert.Equal(t, 1, count(t, db, hasLease))
	assert.Equal(t, 1, count(t, db, hasToken))

	// The published-outbox index is a partial index on created_at for PUBLISHED rows only; rolling
	// its migration back drops just that index.
	publishedIdx := `SELECT COALESCE(max(indexdef), '') FROM pg_indexes WHERE tablename='outbox_events' AND indexname='idx_outbox_published'`
	def := func() string {
		var d string
		require.NoError(t, db.QueryRow(publishedIdx).Scan(&d))
		return d
	}
	up := def()
	assert.Contains(t, up, "(created_at)")
	assert.Contains(t, up, "WHERE")
	assert.Contains(t, up, "'PUBLISHED'")
	require.NoError(t, m.Steps(-1))
	assert.Empty(t, def(), "the down migration drops the index")
	assert.Equal(t, 1, count(t, db, hasToken))
	require.NoError(t, m.Steps(1))
	assert.Equal(t, up, def(), "the up migration recreates the same index")

	// Rolling back the claim-token migration drops only the token.
	require.NoError(t, m.Steps(-2))
	assert.Equal(t, 0, count(t, db, hasToken))
	assert.Equal(t, 1, count(t, db, hasLease))

	// Rolling back the lease migration returns claimed rows to PENDING.
	id := uuid.New().String()
	_, err = db.Exec(`INSERT INTO outbox_events (id, routing_key, payload, status, lease_until) VALUES ($1, 'k', '{}', 'IN_FLIGHT', now())`, id)
	require.NoError(t, err)
	require.NoError(t, m.Steps(-1))
	assert.Equal(t, 0, count(t, db, hasLease))
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM outbox_events WHERE id=$1 AND status='PENDING'`, id))

	require.NoError(t, m.Steps(-1))
	assert.Equal(t, 0, count(t, db, hasTable))

	require.NoError(t, m.Steps(4))
	require.NoError(t, m.Steps(3))
	assert.Equal(t, 1, count(t, db, hasTable))
	assert.Equal(t, 1, count(t, db, hasLease))
	assert.Equal(t, 1, count(t, db, hasToken))
}

type pubCall struct {
	exchange, routingKey string
	body                 json.RawMessage
	correlation, user    any
	userID               any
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
		userID:        ctx.Value(rabbitmq.ContextKeyUserID),
		authorization: ctx.Value(rabbitmq.Key(rabbitmq.HeaderAuthorization)),
	})
	return nil
}

func (f *fakePublisher) snapshot() []pubCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]pubCall(nil), f.calls...)
}

// stuckPublisher models a blocked socket write: it ignores its context and
// only returns when released.
type stuckPublisher struct {
	release chan struct{}
	calls   atomic.Int32
}

func (p *stuckPublisher) Publish(_ context.Context, _, _ string, _ any) error {
	p.calls.Add(1)
	<-p.release
	return nil
}

// hookPublisher runs fn during Publish and succeeds.
type hookPublisher struct{ fn func() }

func (p *hookPublisher) Publish(context.Context, string, string, any) error {
	p.fn()
	return nil
}

// funcPublisher runs fn during Publish and returns its result.
type funcPublisher struct{ fn func() error }

func (p *funcPublisher) Publish(context.Context, string, string, any) error { return p.fn() }

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestOutboxWorker(t *testing.T) {
	db, _ := startPG(t)
	ctx := context.Background()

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
		e.Headers = json.RawMessage(`{"X-Correlation-ID":"corr-1","user":"alice","X-User-ID":"u-42","Authorization":"Bearer leaked"}`)
		require.NoError(t, saveResult(db, ctx, nil, e))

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
		assert.Equal(t, "u-42", calls[0].userID)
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
		require.NoError(t, saveResult(db, ctx, nil, e))

		pub := &fakePublisher{failFor: "evt.fail"}
		w := postgres.NewOutboxWorker(db, pub, "ex", quietLogger())
		require.NoError(t, w.ProcessBatch(ctx))
		assert.Equal(t, domain.OutboxStatusPending, status(e.ID))

		pub.failFor = ""
		require.NoError(t, w.ProcessBatch(ctx))
		assert.Equal(t, domain.OutboxStatusPublished, status(e.ID))
	})

	t.Run("a publisher that blocks forever neither blocks the worker nor holds row locks", func(t *testing.T) {
		reset()
		e := newEvent("evt.slow")
		require.NoError(t, saveResult(db, ctx, nil, e))

		pub := &stuckPublisher{release: make(chan struct{})}
		w := postgres.NewOutboxWorker(db, pub, "ex", quietLogger())
		w.SetPublishTimeout(50 * time.Millisecond)
		start := time.Now()
		require.NoError(t, w.ProcessBatch(ctx))
		assert.Less(t, time.Since(start), 5*time.Second, "ProcessBatch must return despite the stuck publish")
		assert.Equal(t, domain.OutboxStatusPending, status(e.ID), "row released for retry")

		// No lock is held: another transaction can take the row immediately.
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		var id string
		require.NoError(t, tx.QueryRow(`SELECT id FROM outbox_events WHERE id=$1 FOR UPDATE NOWAIT`, e.ID).Scan(&id))
		require.NoError(t, tx.Rollback())

		// While the abandoned call is still stuck nothing else is claimed or published.
		require.NoError(t, w.ProcessBatch(ctx))
		assert.EqualValues(t, 1, pub.calls.Load())

		// Once the stuck call returns, the worker resumes and redelivers the row.
		close(pub.release)
		require.Eventually(t, func() bool {
			require.NoError(t, w.ProcessBatch(ctx))
			return status(e.ID) == domain.OutboxStatusPublished
		}, 5*time.Second, 20*time.Millisecond)
	})

	t.Run("a timed-out publish stops the batch: one call, one goroutine, every claim released", func(t *testing.T) {
		reset()
		ids := make([]string, 5)
		for i := range ids {
			e := newEvent("evt.batch")
			e.CreatedAt = time.Now().UTC().Add(time.Duration(i) * time.Second)
			ids[i] = e.ID
			require.NoError(t, saveResult(db, ctx, nil, e))
		}
		pub := &stuckPublisher{release: make(chan struct{})}
		w := postgres.NewOutboxWorker(db, pub, "ex", quietLogger())
		w.SetPublishTimeout(50 * time.Millisecond)
		require.NoError(t, w.ProcessBatch(ctx))

		assert.EqualValues(t, 1, pub.calls.Load(), "only the first event is attempted; no goroutine per claimed event")
		for _, id := range ids {
			assert.Equal(t, domain.OutboxStatusPending, status(id), "unprocessed claims are released, not left IN_FLIGHT")
		}
		close(pub.release)
		require.Eventually(t, func() bool {
			require.NoError(t, w.ProcessBatch(ctx))
			return count(t, db, `SELECT count(*) FROM outbox_events WHERE status='PUBLISHED'`) == len(ids)
		}, 5*time.Second, 20*time.Millisecond)
	})

	t.Run("a timed-out publish is logged as a stall, not a shutdown", func(t *testing.T) {
		reset()
		e := newEvent("evt.timeout")
		require.NoError(t, saveResult(db, ctx, nil, e))
		var buf bytes.Buffer
		pub := &stuckPublisher{release: make(chan struct{})}
		w := postgres.NewOutboxWorker(db, pub, "ex", slog.New(slog.NewTextHandler(&buf, nil)))
		w.SetPublishTimeout(50 * time.Millisecond)
		require.NoError(t, w.ProcessBatch(ctx))
		assert.Contains(t, buf.String(), "publish abandoned")
		assert.Contains(t, buf.String(), "Failed to publish outbox event")
		assert.NotContains(t, buf.String(), "shutdown")
		assert.Equal(t, domain.OutboxStatusPending, status(e.ID))
		close(pub.release)
		require.Eventually(t, func() bool { return pub.calls.Load() == 1 }, time.Second, 10*time.Millisecond)
	})

	t.Run("a shutdown during publish is logged as a shutdown and releases every claim", func(t *testing.T) {
		reset()
		ids := make([]string, 3)
		for i := range ids {
			e := newEvent("evt.shutdown")
			e.CreatedAt = time.Now().UTC().Add(time.Duration(i) * time.Second)
			ids[i] = e.ID
			require.NoError(t, saveResult(db, ctx, nil, e))
		}
		var buf bytes.Buffer
		pub := &stuckPublisher{release: make(chan struct{})}
		w := postgres.NewOutboxWorker(db, pub, "ex", slog.New(slog.NewTextHandler(&buf, nil)))
		sctx, cancel := context.WithCancel(ctx)
		t.Cleanup(cancel)
		// Cancel sctx once the publisher is called; sctx.Done() also ends the
		// helper if the publisher is never called, so a failure cannot leak it.
		go func() {
			for pub.calls.Load() == 0 {
				select {
				case <-sctx.Done():
					return
				case <-time.After(5 * time.Millisecond):
				}
			}
			cancel()
		}()
		require.NoError(t, w.ProcessBatch(sctx))
		assert.Contains(t, buf.String(), "interrupted by shutdown")
		assert.NotContains(t, buf.String(), "publish abandoned")
		assert.NotContains(t, buf.String(), "Failed to publish outbox event")
		assert.EqualValues(t, 1, pub.calls.Load())
		for _, id := range ids {
			assert.Equal(t, domain.OutboxStatusPending, status(id))
		}
		close(pub.release)
	})

	t.Run("a pre-migration IN_FLIGHT row with NULL claim_token and expired lease is reclaimed", func(t *testing.T) {
		reset()
		e := newEvent("evt.legacy")
		require.NoError(t, saveResult(db, ctx, nil, e))
		// State left by a worker that ran before migration 000007: no claim token.
		_, err := db.Exec(`UPDATE outbox_events SET status='IN_FLIGHT', claim_token=NULL,
			lease_until = now() - interval '1 minute' WHERE id=$1`, e.ID)
		require.NoError(t, err)

		pub := &fakePublisher{}
		w := postgres.NewOutboxWorker(db, pub, "ex", quietLogger())
		require.NoError(t, w.ProcessBatch(ctx))
		require.Len(t, pub.snapshot(), 1)
		assert.Equal(t, domain.OutboxStatusPublished, status(e.ID))
		assert.Equal(t, 1, count(t, db,
			`SELECT count(*) FROM outbox_events WHERE id=$1 AND claim_token IS NULL AND lease_until IS NULL`, e.ID))
	})

	// twoWorkers drives the lease-loss race: worker A claims a row and, while it is
	// publishing, its lease expires and worker B reclaims the row. aOutcome decides
	// how A's publish ends (nil = success, error = failure). B keeps its claim until
	// bRelease is closed. It returns the row id and the status seen right after A
	// finished its mark/release, while B still holds the claim.
	twoWorkers := func(t *testing.T, aOutcome error) (id, statusAfterA string) {
		reset()
		e := newEvent("evt.race")
		require.NoError(t, saveResult(db, ctx, nil, e))

		bClaimed, bRelease, bDone := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		b := postgres.NewOutboxWorker(db, &hookPublisher{fn: func() {
			close(bClaimed)
			<-bRelease
		}}, "ex", quietLogger())

		a := postgres.NewOutboxWorker(db, &funcPublisher{fn: func() error {
			_, err := db.Exec(`UPDATE outbox_events SET lease_until = now() - interval '1 minute' WHERE id=$1`, e.ID)
			require.NoError(t, err)
			go func() { bDone <- b.ProcessBatch(ctx) }()
			select {
			case <-bClaimed:
			case <-time.After(10 * time.Second):
				t.Error("worker B never reclaimed the row")
			}
			return aOutcome
		}}, "ex", quietLogger())

		require.NoError(t, a.ProcessBatch(ctx))
		statusAfterA = status(e.ID)
		close(bRelease)
		require.NoError(t, <-bDone)
		assert.Equal(t, domain.OutboxStatusPublished, status(e.ID), "the current claimant finishes the row")
		return e.ID, statusAfterA
	}

	t.Run("a worker whose lease expired cannot release the new claimant's row", func(t *testing.T) {
		_, after := twoWorkers(t, errors.New("broker down"))
		assert.Equal(t, domain.OutboxStatusInFlight, after, "A's release must not touch B's claim")
	})

	t.Run("a worker whose lease expired cannot mark the new claimant's row published", func(t *testing.T) {
		_, after := twoWorkers(t, nil)
		assert.Equal(t, domain.OutboxStatusInFlight, after, "A's mark must not touch B's claim")
	})

	t.Run("claimed rows are IN_FLIGHT with a lease while publishing and no lock is held", func(t *testing.T) {
		reset()
		e := newEvent("evt.inflight")
		require.NoError(t, saveResult(db, ctx, nil, e))

		seen := make(chan struct{})
		pub := &hookPublisher{fn: func() {
			assert.Equal(t, domain.OutboxStatusInFlight, status(e.ID))
			assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM outbox_events WHERE id=$1 AND lease_until > now()`, e.ID))
			tx, err := db.BeginTx(ctx, nil)
			require.NoError(t, err)
			var id string
			assert.NoError(t, tx.QueryRow(`SELECT id FROM outbox_events WHERE id=$1 FOR UPDATE NOWAIT`, e.ID).Scan(&id), "no row lock during publish")
			require.NoError(t, tx.Rollback())
			close(seen)
		}}
		require.NoError(t, postgres.NewOutboxWorker(db, pub, "ex", quietLogger()).ProcessBatch(ctx))
		<-seen
		assert.Equal(t, domain.OutboxStatusPublished, status(e.ID))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM outbox_events WHERE id=$1 AND lease_until IS NULL`, e.ID))
	})

	t.Run("rows whose lease expired are reclaimed, live leases are not", func(t *testing.T) {
		reset()
		expired, live := newEvent("evt.expired"), newEvent("evt.live")
		require.NoError(t, saveResult(db, ctx, nil, expired))
		require.NoError(t, saveResult(db, ctx, nil, live))
		_, err := db.Exec(`UPDATE outbox_events SET status='IN_FLIGHT', lease_until=now()-interval '1 minute' WHERE id=$1`, expired.ID)
		require.NoError(t, err)
		_, err = db.Exec(`UPDATE outbox_events SET status='IN_FLIGHT', lease_until=now()+interval '1 hour' WHERE id=$1`, live.ID)
		require.NoError(t, err)

		pub := &fakePublisher{}
		require.NoError(t, postgres.NewOutboxWorker(db, pub, "ex", quietLogger()).ProcessBatch(ctx))
		calls := pub.snapshot()
		require.Len(t, calls, 1)
		assert.Equal(t, "evt.expired", calls[0].routingKey)
		assert.Equal(t, domain.OutboxStatusPublished, status(expired.ID))
		assert.Equal(t, domain.OutboxStatusInFlight, status(live.ID))
	})

	t.Run("a worker that dies after claiming is recovered after the lease", func(t *testing.T) {
		reset()
		e := newEvent("evt.crash")
		require.NoError(t, saveResult(db, ctx, nil, e))

		// Claim with a tiny lease, then "crash" (never publish or mark).
		crashed := postgres.NewOutboxWorker(db, &fakePublisher{failFor: "evt.crash"}, "ex", quietLogger())
		crashed.SetLease(100 * time.Millisecond)
		_, err := db.Exec(`UPDATE outbox_events SET status='IN_FLIGHT', lease_until=now()+interval '100 milliseconds' WHERE id=$1`, e.ID)
		require.NoError(t, err)

		pub := &fakePublisher{}
		w := postgres.NewOutboxWorker(db, pub, "ex", quietLogger())
		require.NoError(t, w.ProcessBatch(ctx))
		assert.Empty(t, pub.snapshot(), "lease still valid")
		time.Sleep(300 * time.Millisecond)
		require.NoError(t, w.ProcessBatch(ctx))
		assert.Len(t, pub.snapshot(), 1)
		assert.Equal(t, domain.OutboxStatusPublished, status(e.ID))
	})

	t.Run("malformed headers are tolerated", func(t *testing.T) {
		reset()
		e := newEvent("evt.qual.checked")
		e.Headers = json.RawMessage(`[1,2]`)
		require.NoError(t, saveResult(db, ctx, nil, e))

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
		require.NoError(t, saveResult(db, ctx, nil, locked))
		require.NoError(t, saveResult(db, ctx, nil, free))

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
		assert.Contains(t, postgres.ClaimOutboxSQL, "FOR UPDATE SKIP LOCKED")
	})

	t.Run("claim, scan and iteration errors are returned", func(t *testing.T) {
		reset()
		e := newEvent("evt.qual.checked")
		require.NoError(t, saveResult(db, ctx, nil, e))
		w := postgres.NewOutboxWorker(db, &fakePublisher{}, "ex", quietLogger())

		w.SetClaimSQL(`SELECT nope FROM outbox_events LIMIT $1 OFFSET $2*0`)
		assert.ErrorContains(t, w.ProcessBatch(ctx), "claim outbox events")

		w.SetClaimSQL(`SELECT id, routing_key, NULL::jsonb, headers, claim_token FROM outbox_events LIMIT $1 OFFSET $2*0`)
		assert.ErrorContains(t, w.ProcessBatch(ctx), "scan outbox event")

		require.NoError(t, saveResult(db, ctx, nil, newEvent("boom")))
		w.SetClaimSQL(`SELECT id, routing_key, CASE WHEN routing_key='boom' THEN (1/(length(routing_key)-4))::text::jsonb ELSE payload END, headers, COALESCE(claim_token, gen_random_uuid())
			FROM outbox_events LIMIT $1 OFFSET $2*0`)
		assert.ErrorContains(t, w.ProcessBatch(ctx), "iterate outbox events")
	})

	t.Run("mark-published failure is returned and release failure is logged", func(t *testing.T) {
		reset()
		require.NoError(t, saveResult(db, ctx, nil, newEvent("evt.qual.checked")))
		_, err := db.Exec(`
			CREATE FUNCTION fail_update() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
				IF NEW.status <> 'IN_FLIGHT' THEN RAISE EXCEPTION 'no updates'; END IF;
				RETURN NEW; END $$;
			CREATE TRIGGER fail_update BEFORE UPDATE ON outbox_events FOR EACH ROW EXECUTE FUNCTION fail_update();`)
		require.NoError(t, err)
		defer func() { _, _ = db.Exec(`DROP TRIGGER fail_update ON outbox_events; DROP FUNCTION fail_update();`) }()

		w := postgres.NewOutboxWorker(db, &fakePublisher{}, "ex", quietLogger())
		assert.ErrorContains(t, w.ProcessBatch(ctx), "mark outbox event")

		// A failed publish whose release also fails leaves the row IN_FLIGHT.
		reset()
		e := newEvent("evt.fail")
		require.NoError(t, saveResult(db, ctx, nil, e))
		require.NoError(t, postgres.NewOutboxWorker(db, &fakePublisher{failFor: "evt.fail"}, "ex", quietLogger()).ProcessBatch(ctx))
		assert.Equal(t, domain.OutboxStatusInFlight, status(e.ID))
	})

	t.Run("begin failure", func(t *testing.T) {
		bad, err := sql.Open("postgres", "postgres://user:pass@127.0.0.1:1/bad?sslmode=disable&connect_timeout=1")
		require.NoError(t, err)
		w := postgres.NewOutboxWorker(bad, &fakePublisher{}, "ex", quietLogger())
		assert.ErrorContains(t, w.ProcessBatch(ctx), "claim outbox events")
	})

	t.Run("Start polls until cancelled and survives batch errors", func(t *testing.T) {
		reset()
		e := newEvent("evt.qual.checked")
		require.NoError(t, saveResult(db, ctx, nil, e))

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
