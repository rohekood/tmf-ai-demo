package postgres_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
	"tmf/services/qualification/internal/core/domain"
	"tmf/services/qualification/internal/infrastructure/postgres"
)

var (
	keysOnce sync.Once
	keys     *erasure.Keys
)

// testKeys are the public development keys (APP_ENV=test), loaded once: the loader warns each time.
func testKeys(t *testing.T) *erasure.Keys {
	t.Helper()
	keysOnce.Do(func() {
		var err error
		keys, err = erasure.LoadConsumerKeys(func(k string) string {
			if k == erasure.EnvAppEnv {
				return "test"
			}
			return ""
		})
		require.NoError(t, err)
	})
	return keys
}

const outboxRetention = 7 * 24 * time.Hour

func newEraser(t *testing.T, db *sql.DB) *postgres.Eraser {
	t.Helper()
	return postgres.NewEraser(db, testKeys(t), outboxRetention)
}

// guarded is the session repository and the transaction manager with the ledger check on, as the
// service runs with the erasure consumer enabled.
func guarded(t *testing.T, db *sql.DB) (interface {
	CreateIfAbsent(context.Context, *domain.QualificationSession) (bool, error)
}, *postgres.TxManager) {
	t.Helper()
	return postgres.NewSessionRepository(db, postgres.WithErasureKeys(testKeys(t))),
		postgres.NewTxManager(db, postgres.WithErasureKeys(testKeys(t)))
}

func headersOf(user string) json.RawMessage {
	return json.RawMessage(`{"X-Correlation-ID":"corr","user":"` + user + `","X-User-ID":"` + user + `"}`)
}

type seed struct {
	pending, inflight, published, old, staff string
}

// seeded stores, as the customer, two sessions with a typed address and outbox rows that carry the
// customer as the acting user (pending, in flight, published, and a published one older than the
// retention); a staff member's row; and a session and a row of another customer.
func seeded(t *testing.T, db *sql.DB, customer string) seed {
	t.Helper()
	ctx := asUser(customer)
	ev := func(user string) domain.OutboxEvent {
		e := newEvent("evt.qual.checked")
		e.Headers = headersOf(user)
		return e
	}
	var s seed
	for i := range 2 {
		sess := newSession()
		sess.CustomerID = customer
		sess.Address = domain.Address{Street: "Secret Street", Number: "12", City: "Tallinn", Zip: "10111"}
		e := ev(customer)
		require.NoError(t, saveResult(db, ctx, sess, e))
		if i == 0 {
			s.pending = e.ID
		}
	}
	mk := func(status string, age time.Duration) string {
		e := ev(customer)
		e.CreatedAt = time.Now().UTC().Add(-age)
		require.NoError(t, saveResult(db, ctx, nil, e))
		_, err := db.Exec(`UPDATE outbox_events SET status = $1 WHERE id = $2`, status, e.ID)
		require.NoError(t, err)
		return e.ID
	}
	s.inflight = mk("IN_FLIGHT", 0)
	s.published = mk("PUBLISHED", time.Hour)
	s.old = mk("PUBLISHED", 100*24*time.Hour)
	staff := ev("staff-1")
	require.NoError(t, saveResult(db, asUser("staff-1"), nil, staff))
	s.staff = staff.ID
	other := uuid.NewString()
	o := newSession()
	o.CustomerID = other
	require.NoError(t, saveResult(db, asUser(other), o, ev(other)))
	return s
}

type outboxRow struct {
	status  string
	payload string
	headers string
}

func rowOf(t *testing.T, db *sql.DB, id string) outboxRow {
	t.Helper()
	var r outboxRow
	require.NoError(t, db.QueryRow(`SELECT status, payload::text, headers::text FROM outbox_events WHERE id = $1`, id).Scan(&r.status, &r.payload, &r.headers))
	return r
}

func confirmations(t *testing.T, db *sql.DB, ref string) []erasure.Confirmation {
	t.Helper()
	rows, err := db.Query(`SELECT payload FROM outbox_events WHERE routing_key = $1 AND payload->>'customerRef' = $2 ORDER BY created_at, id`, erasure.ConfirmationRoutingKey, ref)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var out []erasure.Confirmation
	for rows.Next() {
		var raw []byte
		require.NoError(t, rows.Scan(&raw))
		var c erasure.Confirmation
		require.NoError(t, json.Unmarshal(raw, &c))
		out = append(out, c)
	}
	require.NoError(t, rows.Err())
	return out
}

func TestEraseCustomer_DeletesSessionsRedactsTheAuditScrubsTheOutboxAndConfirms(t *testing.T) {
	db, _ := startPG(t)
	customer := uuid.NewString()
	s := seeded(t, db, customer)
	ref := testKeys(t).CustomerRef(customer)
	require.Positive(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data->>'customer_id' = $1`, customer))

	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), strings.ToUpper(customer)), "an id in another form is the same customer")

	// Sessions: the typed address is gone, another customer's session stays.
	assert.Zero(t, count(t, db, `SELECT count(*) FROM qualification_sessions WHERE customer_id = $1`, customer))
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM qualification_sessions`))
	// Audit: no row names the customer or the address any more, and the rows are kept, redacted.
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE original_data::text LIKE $1 OR new_data::text LIKE $1 OR user_name = $2 OR query LIKE $1 OR original_data::text LIKE '%Secret Street%' OR new_data::text LIKE '%Secret Street%'`,
		"%"+customer+"%", customer))
	assert.Positive(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'qualification_sessions' AND new_data->>'redacted' = 'true' AND new_data->>'customer_id' LIKE 'erased-%' AND new_data->>'status' = 'Qualified' AND new_data->>'address' IS NULL AND new_data->>'qualified_offers' IS NULL`))
	assert.Positive(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'qualification_sessions' AND action = 'D' AND original_data->>'redacted' = 'true'`))
	// Outbox: rows written as the customer lose payload and user, the relayable ones are DEAD.
	for _, id := range []string{s.pending, s.inflight} {
		r := rowOf(t, db, id)
		assert.Equal(t, domain.OutboxStatusDead, r.status)
		assert.JSONEq(t, `{"redacted": true}`, r.payload)
		assert.JSONEq(t, `{"X-Correlation-ID":"corr"}`, r.headers, "the user goes, the correlation id stays")
	}
	published := rowOf(t, db, s.published)
	assert.Equal(t, domain.OutboxStatusPublished, published.status)
	assert.JSONEq(t, `{"redacted": true}`, published.payload)
	assert.JSONEq(t, `{"X-Correlation-ID":"corr"}`, published.headers)
	old := rowOf(t, db, s.old)
	assert.JSONEq(t, `{"status":"Qualified"}`, old.payload, "older than the retention: the pruner's")
	assert.JSONEq(t, `{"X-Correlation-ID":"corr"}`, old.headers, "but the user is cleared")
	staff := rowOf(t, db, s.staff)
	assert.Equal(t, domain.OutboxStatusPending, staff.status)
	assert.JSONEq(t, `{"status":"Qualified"}`, staff.payload)
	assert.Contains(t, staff.headers, "staff-1")
	// Tombstone and confirmation.
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = $1`, ref))
	got := confirmations(t, db, ref)
	require.Len(t, got, 1)
	assert.Equal(t, "qualification", got[0].Service)
	assert.Equal(t, erasure.OutcomeErased, got[0].Outcome)
	assert.EqualValues(t, 2, got[0].Counts["qualification_sessions"])
	assert.Positive(t, got[0].Counts["audit.logged_actions"])
	assert.EqualValues(t, 4, got[0].Counts["outbox_events"])
	assert.EqualValues(t, 5, got[0].Counts["outbox_events.headers"])
	var payload, headers, status string
	require.NoError(t, db.QueryRow(`SELECT payload::text, headers::text, status FROM outbox_events WHERE routing_key = $1 AND payload->>'customerRef' = $2`, erasure.ConfirmationRoutingKey, ref).Scan(&payload, &headers, &status))
	assert.NotContains(t, payload, customer)
	assert.JSONEq(t, `{}`, headers, "the confirmation carries no user")
	assert.Equal(t, domain.OutboxStatusPending, status)
}

// The acting user is stored under X-User-ID, under user, or both: a row naming the customer under
// either key is scrubbed, and the key that names someone else is left alone.
func TestEraseCustomer_FindsTheCustomersOutboxRowsByEitherHeaderKey(t *testing.T) {
	db, _ := startPG(t)
	customer := uuid.NewString()
	add := func(headers string) string {
		e := newEvent("evt.qual.checked")
		e.Headers = json.RawMessage(headers)
		require.NoError(t, saveResult(db, context.Background(), nil, e))
		return e.ID
	}
	byID := add(`{"X-User-ID":"` + customer + `","X-Correlation-ID":"c"}`)
	byUser := add(`{"user":"` + customer + `","X-Correlation-ID":"c"}`)
	mixed := add(`{"user":"staff-1","X-User-ID":"staff-2"}`)

	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))

	for _, id := range []string{byID, byUser} {
		r := rowOf(t, db, id)
		assert.Equal(t, domain.OutboxStatusDead, r.status)
		assert.JSONEq(t, `{"X-Correlation-ID":"c"}`, r.headers)
	}
	r := rowOf(t, db, mixed)
	assert.Equal(t, domain.OutboxStatusPending, r.status)
	assert.JSONEq(t, `{"user":"staff-1","X-User-ID":"staff-2"}`, r.headers)
}

func TestEraseCustomer_SecondDeliveryUnknownAndOddIds(t *testing.T) {
	db, _ := startPG(t)
	ctx := context.Background()

	t.Run("a second delivery changes nothing and confirms again as nothing_found", func(t *testing.T) {
		customer := uuid.NewString()
		seeded(t, db, customer)
		eraser := newEraser(t, db)
		require.NoError(t, eraser.EraseCustomer(ctx, customer))
		tombstones := func() int {
			return count(t, db, `SELECT count(DISTINCT new_data->>'customer_id') FROM audit.logged_actions WHERE new_data->>'customer_id' LIKE 'erased-%'`)
		}
		before := tombstones()

		require.NoError(t, eraser.EraseCustomer(ctx, customer))

		assert.Equal(t, before, tombstones(), "no second tombstone id")
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = $1`, testKeys(t).CustomerRef(customer)))
		got := confirmations(t, db, testKeys(t).CustomerRef(customer))
		require.Len(t, got, 2)
		assert.Equal(t, erasure.OutcomeErased, got[0].Outcome)
		assert.Equal(t, erasure.OutcomeNothingFound, got[1].Outcome)
	})

	t.Run("an unknown customer is nothing_found and still tombstoned", func(t *testing.T) {
		customer := uuid.NewString()
		require.NoError(t, newEraser(t, db).EraseCustomer(ctx, customer))
		got := confirmations(t, db, testKeys(t).CustomerRef(customer))
		require.Len(t, got, 1)
		assert.Equal(t, erasure.OutcomeNothingFound, got[0].Outcome)
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = $1`, testKeys(t).CustomerRef(customer)))
	})

	t.Run("an id that is not a uuid cannot be in the uuid column and is not a failure", func(t *testing.T) {
		customer := "cust-" + uuid.NewString()
		require.NoError(t, newEraser(t, db).EraseCustomer(ctx, customer))
		got := confirmations(t, db, testKeys(t).CustomerRef(customer))
		require.Len(t, got, 1)
		assert.Equal(t, erasure.OutcomeNothingFound, got[0].Outcome)
	})

	t.Run("a blank id is refused and changes nothing", func(t *testing.T) {
		err := newEraser(t, db).EraseCustomer(ctx, " ")
		require.ErrorIs(t, err, erasure.ErrInvalidCustomerID)
		assert.Zero(t, count(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = $1`, testKeys(t).CustomerRef(" ")))
	})

	t.Run("storable is true only for the canonical uuid form", func(t *testing.T) {
		id := uuid.NewString()
		assert.True(t, postgres.Storable(id))
		assert.False(t, postgres.Storable(strings.ToUpper(id)))
		assert.False(t, postgres.Storable("{"+id+"}"))
		assert.False(t, postgres.Storable("cust-1"))
	})
}

var errCommit = errors.New("commit failed")

func TestEraseCustomer_FailureLeavesTheCustomerWhole(t *testing.T) {
	db, _ := startPG(t)
	ctx := context.Background()
	for _, tc := range []struct{ name, needle string }{
		{"user setting", "set_config"},
		{"customer lock", "pg_advisory_xact_lock"},
		{"session delete", "DELETE FROM qualification_sessions"},
		{"audit redaction", "audit.redact_subject"},
		{"outbox scrub", "redacted"},
		{"outbox headers", "SET headers = headers"},
		{"tombstone", "INSERT INTO erased_customers"},
		{"confirmation", "INSERT INTO outbox_events"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			customer := uuid.NewString()
			s := seeded(t, db, customer)
			eraser := newEraser(t, db)
			eraser.FailOn(db, tc.needle)

			err := eraser.EraseCustomer(ctx, customer)

			require.ErrorContains(t, err, "division by zero")
			assert.NotContains(t, err.Error(), customer, "the error reaches the DLQ and the logs")
			assertWhole(t, db, customer, s)
		})
	}

	t.Run("commit", func(t *testing.T) {
		customer := uuid.NewString()
		s := seeded(t, db, customer)
		eraser := newEraser(t, db)
		eraser.FailCommit(db, errCommit)
		require.ErrorIs(t, eraser.EraseCustomer(ctx, customer), errCommit)
		assertWhole(t, db, customer, s)
	})

	t.Run("begin", func(t *testing.T) {
		customer := uuid.NewString()
		eraser := newEraser(t, db)
		eraser.FailBegin(errCommit)
		require.ErrorIs(t, eraser.EraseCustomer(ctx, customer), errCommit)
	})
}

func assertWhole(t *testing.T, db *sql.DB, customer string, s seed) {
	t.Helper()
	assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM qualification_sessions WHERE customer_id = $1`, customer), "rolled back")
	assert.Equal(t, domain.OutboxStatusPending, rowOf(t, db, s.pending).status)
	assert.Contains(t, rowOf(t, db, s.pending).headers, customer)
	assert.Empty(t, confirmations(t, db, testKeys(t).CustomerRef(customer)))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = $1`, testKeys(t).CustomerRef(customer)))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data->>'redacted' = 'true'`))
}

// The erase is a write of the system whoever is in the context, and it pseudonymises the audit
// user_name of the customer's own writes (PERSONAL_DATA.md 4.8): a staff name stays.
func TestEraseCustomer_RunsAsTheSystemAndPseudonymisesTheActor(t *testing.T) {
	db, _ := startPG(t)
	customer, other := uuid.NewString(), uuid.NewString()
	seeded(t, db, customer)
	// The customer as the actor of a write that names another customer, and a staff write.
	o := newSession()
	o.CustomerID = other
	require.NoError(t, saveResult(db, asUser(customer), o, newEvent("evt.qual.checked")))
	o2 := newSession()
	o2.CustomerID = other
	require.NoError(t, saveResult(db, asUser("staff-1"), o2, newEvent("evt.qual.checked")))
	var started time.Time
	require.NoError(t, db.QueryRow(`SELECT coalesce(max(action_tstamp_clk), 'epoch'::timestamptz) FROM audit.logged_actions`).Scan(&started))

	require.NoError(t, newEraser(t, db).EraseCustomer(asUser(customer), customer))

	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = $1`, customer))
	assert.Positive(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = 'staff-1'`))
	assert.Positive(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name LIKE 'erased-%' AND new_data->>'customer_id' = $1`, other))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE action_tstamp_clk > $1 AND user_name NOT IN ('system.qualification') AND action = 'D'`, started), "the erase's own deletes are the system's")
	assert.Positive(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE action_tstamp_clk > $1 AND user_name = 'system.qualification' AND action = 'D'`, started))
}

// After the erase nothing a late or redelivered command carries can bring the customer back.
func TestLateWrites_AfterTheEraseStoreNothingOfTheCustomer(t *testing.T) {
	db, _ := startPG(t)
	ctx := context.Background()
	customer := uuid.NewString()
	require.NoError(t, newEraser(t, db).EraseCustomer(ctx, customer))
	repo, tm := guarded(t, db)
	create := func(ctx context.Context, sess *domain.QualificationSession) (bool, error) {
		var inserted bool
		err := tm.Run(ctx, func(ctx context.Context) (err error) {
			inserted, err = repo.CreateIfAbsent(ctx, sess)
			return err
		})
		return inserted, err
	}

	t.Run("a session of the erased customer is refused, in any form of the id", func(t *testing.T) {
		for _, id := range []string{customer, strings.ToUpper(customer), "{" + customer + "}"} {
			sess := newSession()
			sess.CustomerID = id
			inserted, err := create(asUser(customer), sess)
			require.ErrorIs(t, err, domain.ErrCustomerErased)
			assert.False(t, inserted)
		}
		assert.Zero(t, count(t, db, `SELECT count(*) FROM qualification_sessions WHERE customer_id = $1`, customer))
	})

	t.Run("a live customer and an anonymous check are not blocked", func(t *testing.T) {
		live := newSession()
		live.CustomerID = uuid.NewString()
		inserted, err := create(context.Background(), live)
		require.NoError(t, err)
		assert.True(t, inserted)
		anon := newSession()
		inserted, err = create(context.Background(), anon)
		require.NoError(t, err)
		assert.True(t, inserted)
	})

	t.Run("without the keys no ledger is read", func(t *testing.T) {
		sess := newSession()
		sess.CustomerID = customer
		require.NoError(t, runTx(db, context.Background(), func(ctx context.Context) error {
			inserted, err := postgres.NewSessionRepository(db).CreateIfAbsent(ctx, sess)
			assert.True(t, inserted)
			return err
		}))
	})
}

// The acting user of a write is checked too: an erased customer acting for something else is
// audited as the system and leaves no user in the outbox headers.
func TestLateWrites_AnErasedActorIsTheSystem(t *testing.T) {
	db, _ := startPG(t)
	ctx := context.Background()
	customer := uuid.NewString()
	require.NoError(t, newEraser(t, db).EraseCustomer(ctx, customer))
	_, tm := guarded(t, db)
	outbox := postgres.NewOutboxRepository(db)
	write := func(tm *postgres.TxManager, user string) (sessionID, eventID string) {
		sess, e := newSession(), newEvent("evt.qual.checked")
		e.Headers = headersOf(user)
		require.NoError(t, tm.Run(asUser(user), func(ctx context.Context) error {
			if _, err := postgres.NewSessionRepository(db).CreateIfAbsent(ctx, sess); err != nil {
				return err
			}
			return outbox.Add(ctx, e)
		}))
		return sess.ID, e.ID
	}

	t.Run("erased actor", func(t *testing.T) {
		sid, eid := write(tm, customer)
		var user string
		require.NoError(t, db.QueryRow(`SELECT user_name FROM audit.logged_actions WHERE new_data->>'id' = $1`, sid).Scan(&user))
		assert.Equal(t, "system.qualification", user)
		assert.JSONEq(t, `{"X-Correlation-ID":"corr"}`, rowOf(t, db, eid).headers)
	})

	t.Run("a live actor keeps its identity", func(t *testing.T) {
		live := uuid.NewString()
		sid, eid := write(tm, live)
		var user string
		require.NoError(t, db.QueryRow(`SELECT user_name FROM audit.logged_actions WHERE new_data->>'id' = $1`, sid).Scan(&user))
		assert.Equal(t, live, user)
		assert.Contains(t, rowOf(t, db, eid).headers, live)
	})

	t.Run("without the keys the actor is not checked", func(t *testing.T) {
		sid, _ := write(postgres.NewTxManager(db), customer)
		var user string
		require.NoError(t, db.QueryRow(`SELECT user_name FROM audit.logged_actions WHERE new_data->>'id' = $1`, sid).Scan(&user))
		assert.Equal(t, customer, user)
	})

	t.Run("the system user is not checked", func(t *testing.T) {
		require.NoError(t, tm.RunAs(ctx, postgres.SystemUser, func(ctx context.Context) error {
			_, err := postgres.NewSessionRepository(db).CreateIfAbsent(ctx, newSession())
			return err
		}))
	})

	t.Run("headers that are not an object are stored as they are", func(t *testing.T) {
		assert.Equal(t, json.RawMessage(`"x"`), postgres.WithoutUser(json.RawMessage(`"x"`)))
		assert.JSONEq(t, `{"a":"b"}`, string(postgres.WithoutUser(json.RawMessage(`{"a":"b","user":"u","X-User-ID":"u"}`))))
	})
}

func TestLedgerFailuresAreReportedAndStoreNothing(t *testing.T) {
	db, _ := startPG(t)
	repo, tm := guarded(t, db)
	customer := uuid.NewString()
	_, err := db.Exec(`ALTER TABLE erased_customers RENAME TO erased_customers_away`)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = db.Exec(`ALTER TABLE erased_customers_away RENAME TO erased_customers`) })

	sess := newSession()
	sess.CustomerID = customer
	err = tm.Run(context.Background(), func(ctx context.Context) error {
		_, err := repo.CreateIfAbsent(ctx, sess)
		return err
	})
	require.ErrorContains(t, err, "check erasure ledger")
	err = tm.Run(asUser(customer), func(context.Context) error { return nil })
	require.ErrorContains(t, err, "check erasure ledger", "the acting user's check")
	assert.Zero(t, count(t, db, `SELECT count(*) FROM qualification_sessions WHERE id = $1`, sess.ID))

	t.Run("a lock that cannot be taken", func(t *testing.T) {
		tx, err := db.Begin()
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		_, err = tx.Exec(`SELECT 1/0`)
		require.Error(t, err) // the transaction is aborted: the next statement fails
		_, err = postgres.Erased(context.Background(), testKeys(t), tx, customer)
		require.ErrorContains(t, err, "lock customer")
	})

	t.Run("a blank id or no keys has nothing to check", func(t *testing.T) {
		gone, err := postgres.Erased(context.Background(), testKeys(t), db, "")
		require.NoError(t, err)
		assert.False(t, gone)
		gone, err = postgres.Erased(context.Background(), nil, db, customer)
		require.NoError(t, err)
		assert.False(t, gone)
	})
}

// A write and the erase of the same customer take turns on the customer's lock: the write that
// commits second sees the other.
func TestErase_AndWritesOfOneCustomerTakeTurns(t *testing.T) {
	db, _ := startPG(t)
	db.SetMaxOpenConns(10)
	ctx := context.Background()
	repo, tm := guarded(t, db)
	blocked := func(done chan error) bool {
		select {
		case err := <-done:
			done <- err // hand the result back for the caller's own check
			return false
		case <-time.After(400 * time.Millisecond):
			return true
		}
	}

	t.Run("a session write waits for an erase that is committing and then sees the ledger", func(t *testing.T) {
		customer := uuid.NewString()
		ref := testKeys(t).CustomerRef(customer)
		tx, err := db.Begin()
		require.NoError(t, err)
		_, err = tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, ref)
		require.NoError(t, err)
		_, err = tx.Exec(erasure.LedgerInsertSQL, ref)
		require.NoError(t, err)
		sess := newSession()
		sess.CustomerID = customer
		done := make(chan error, 1)
		go func() {
			done <- tm.Run(ctx, func(ctx context.Context) error {
				_, err := repo.CreateIfAbsent(ctx, sess)
				return err
			})
		}()
		assert.True(t, blocked(done), "the write waits for the customer's lock")
		require.NoError(t, tx.Commit())
		require.ErrorIs(t, <-done, domain.ErrCustomerErased)
		assert.Zero(t, count(t, db, `SELECT count(*) FROM qualification_sessions WHERE id = $1`, sess.ID))
	})

	t.Run("an erase waits for a write that is committing and then removes it", func(t *testing.T) {
		customer := uuid.NewString()
		ref := testKeys(t).CustomerRef(customer)
		tx, err := db.Begin()
		require.NoError(t, err)
		_, err = tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, ref)
		require.NoError(t, err)
		sess := newSession()
		_, err = tx.Exec(`INSERT INTO qualification_sessions (id, customer_id, address, qualified_offers, status) VALUES ($1, $2, '{}', '[]', 'Qualified')`, sess.ID, customer)
		require.NoError(t, err)
		done := make(chan error, 1)
		go func() { done <- newEraser(t, db).EraseCustomer(ctx, customer) }()
		assert.True(t, blocked(done), "the erase waits for the customer's lock")
		require.NoError(t, tx.Commit())
		require.NoError(t, <-done)
		assert.Zero(t, count(t, db, `SELECT count(*) FROM qualification_sessions WHERE customer_id = $1`, customer))
	})
}

// The erasure migrations are the kit's templates, rendered once and committed, with the lock
// timeout every migration sets: a template change in pkg/erasure that is not regenerated here
// would leave this service on the old SQL.
func TestErasureMigrations_AreTheKitsTemplatesRendered(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile("migrations/" + name)
		require.NoError(t, err)
		return string(b)
	}
	const lock = "SET LOCAL lock_timeout = '5s';\n\n"
	up, down := erasure.LedgerMigration()
	assert.Equal(t, lock+up, read("000009_erased_customers.up.sql"))
	assert.Equal(t, "-- LOSSY: drops the tombstone ledger, so a late command of an erased customer would recreate a session; the ledger is rebuilt only by running the erase again.\n"+lock+down,
		read("000009_erased_customers.down.sql"))

	auditUp, auditDown, err := erasure.AuditRedactMigration(erasure.AuditRedactConfig{
		AppRole: "current_user", PseudonymiseActor: true,
		Tables: []erasure.AuditTable{{Name: "qualification_sessions", Keep: []string{"id", "status", "created_at", "expires_at"}}},
	})
	require.NoError(t, err)
	assert.Equal(t, lock+auditUp, read("000010_audit_redact.up.sql"))
	assert.Equal(t, lock+auditDown, read("000010_audit_redact.down.sql"))

	// The lookup indexes, one single-statement file each (no lock_timeout: CONCURRENTLY cannot run in
	// a transaction, MIGRATIONS.md s.3), then the function re-rendered with the indexed lookup.
	cfg := erasure.AuditRedactConfig{
		AppRole: "current_user", PseudonymiseActor: true,
		Tables: []erasure.AuditTable{{Name: "qualification_sessions", Keep: []string{"id", "status", "created_at", "expires_at"}}},
	}
	idx, err := erasure.AuditRedactIndexMigrations(cfg)
	require.NoError(t, err)
	require.Len(t, idx, len(auditIndexFiles))
	for i, m := range idx {
		assert.Equal(t, m.Up, read(auditIndexFiles[i]+".up.sql"))
		assert.Equal(t, m.Down, read(auditIndexFiles[i]+".down.sql"))
		assert.True(t, strings.HasSuffix(auditIndexFiles[i], m.Name), "file %s is named for the index %s", auditIndexFiles[i], m.Name)
	}
	cfg.IndexedLookup = true
	indexedUp, _, err := erasure.AuditRedactMigration(cfg)
	require.NoError(t, err)
	assert.Equal(t, lock+indexedUp, read("000015_audit_redact_indexed_lookup.up.sql"))
	assert.Equal(t, lock+auditUp, read("000015_audit_redact_indexed_lookup.down.sql"), "down restores the rendering of 000010")
	assert.NotEqual(t, auditUp, indexedUp)
}

// the index migration files in the order the kit returns them.
var auditIndexFiles = []string{
	"000012_audit_redact_original_customer_id",
	"000013_audit_redact_new_customer_id",
	"000014_audit_redact_user_name",
}

// Applied on a database that already holds audit rows (the state before 000012), the index files and
// the re-rendered function leave the erase redacting exactly the rows it redacted before, and the
// indexes are valid. The older function keeps working with the indexes (rollback needs nothing).
func TestMigrations000012To000015_IndexesOnExistingAuditRowsKeepTheEraseTheSame(t *testing.T) {
	db, url := startPGAt(t, 11)
	before, after := uuid.NewString(), uuid.NewString()
	seeded(t, db, before)
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), before))
	// The twin erased with the scanning function: its confirmation counts the seeded rows and the
	// audit rows the erase's own writes produced (they carry the customer id too), so the count is
	// only comparable with another customer seeded and erased the same way.
	wantGot := confirmations(t, db, testKeys(t).CustomerRef(before))
	require.Len(t, wantGot, 1)
	wantRows := wantGot[0].Counts["audit.logged_actions"]
	require.Positive(t, wantRows)
	assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM pg_indexes WHERE schemaname = 'audit' AND indexname LIKE 'audit_redact_%'`))

	m, err := migrate.New("file://migrations", url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	require.NoError(t, m.Up())
	assert.Equal(t, 3, count(t, db, `SELECT count(*) FROM pg_indexes WHERE schemaname = 'audit' AND tablename = 'logged_actions' AND indexname LIKE 'audit_redact_%'`))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid WHERE c.relname LIKE 'audit_redact_%' AND NOT i.indisvalid`))

	seeded(t, db, after)
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), after))
	ref := testKeys(t).CustomerRef(after)
	got := confirmations(t, db, ref)
	require.Len(t, got, 1)
	assert.EqualValues(t, wantRows, got[0].Counts["audit.logged_actions"], "the indexed function redacts as many rows as the scanning one did")
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE original_data::text LIKE $1 OR new_data::text LIKE $1 OR user_name = $2`, "%"+after+"%", after))

	// Rows reachable through one predicate of the indexed function's WHERE only: every row seeded above
	// is reached by several, so narrowing the WHERE to drop the new_data predicate, or the user_name
	// one, must fail here.
	only := uuid.NewString()
	other := uuid.NewString()
	_, err = db.Exec(`INSERT INTO audit.logged_actions (schema_name, table_name, user_name, transaction_id, action, original_data, new_data, query)
	                  VALUES ('public', 'qualification_sessions', 'staff-1', 7, 'I', NULL, jsonb_build_object('id', 'only-new-data', 'customer_id', $1::text, 'address', 'Secret Street'), 'INSERT ... personal text'),
	                         ('public', 'qualification_sessions', $1, 8, 'I', NULL, jsonb_build_object('id', 'only-user-name', 'customer_id', $2::text, 'address', 'Other Street'), 'INSERT ... personal text')`, only, other)
	require.NoError(t, err)
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), only))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE original_data::text LIKE $1 OR new_data::text LIKE $1 OR user_name = $2 OR query LIKE '%personal text'`, "%"+only+"%", only),
		"neither the row that names the customer only in new_data nor the one that has it only as user_name keeps it")
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data ->> 'id' = 'only-new-data' AND new_data ->> 'redacted' = 'true' AND user_name = 'staff-1' AND query IS NULL`),
		"the new_data-only row is redacted and keeps its staff user_name")
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data ->> 'id' = 'only-user-name' AND new_data ->> 'customer_id' = $1 AND new_data -> 'redacted' IS NULL AND user_name LIKE 'erased-%' AND query IS NULL`, other),
		"the user_name-only row loses the actor and the statement text and keeps another customer's data")

	// Rolling back the function migration alone: the previous function works with the indexes in place.
	require.NoError(t, m.Steps(-1))
	last := uuid.NewString()
	seeded(t, db, last)
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), last))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE original_data::text LIKE $1 OR new_data::text LIKE $1 OR user_name = $2`, "%"+last+"%", last))
}

func TestMigrations000009To000015_DownThenUpRoundTrip(t *testing.T) {
	db, url := startPG(t)
	m, err := migrate.New("file://migrations", url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	require.NoError(t, m.Steps(-7), "000015 to 000009 down")
	assert.Zero(t, count(t, db, `SELECT count(*) FROM pg_proc WHERE proname IN ('redact_subject', 'redact_sessions')`))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM information_schema.tables WHERE table_name = 'erased_customers'`))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM pg_indexes WHERE schemaname = 'audit' AND indexname LIKE 'audit_redact_%'`))
	require.NoError(t, m.Steps(7), "000009 to 000015 up again")
	assert.Equal(t, 3, count(t, db, `SELECT count(*) FROM pg_indexes WHERE schemaname = 'audit' AND indexname LIKE 'audit_redact_%'`))
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM pg_proc WHERE proname = 'redact_sessions'`))
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM information_schema.tables WHERE table_name = 'erased_customers'`))
}

// DEAD is the status the kit's scrub moves a pending row to, and the relay never claims it.
func TestOutboxStatusDead_IsTheKitsTerminalStatus(t *testing.T) {
	assert.Equal(t, erasure.TerminalOutboxStatus, domain.OutboxStatusDead)
	assert.Equal(t, "qualification", postgres.ServiceName)
}

// The confirmation goes to privacy.events with no user, whatever its row holds; the rows the erase
// made DEAD are never relayed; every other event keeps the service's exchange and its headers.
func TestOutboxWorker_RelaysTheConfirmationToPrivacyEventsWithoutAUser(t *testing.T) {
	db, _ := startPG(t)
	ctx := context.Background()
	customer := uuid.NewString()
	s := seeded(t, db, customer)
	require.NoError(t, newEraser(t, db).EraseCustomer(ctx, customer))
	_, err := db.Exec(`UPDATE outbox_events SET headers = '{"user":"u-1","X-User-ID":"u-1","X-Correlation-ID":"c-1"}' WHERE routing_key = $1`, erasure.ConfirmationRoutingKey)
	require.NoError(t, err)
	pub := &fakePublisher{}

	require.NoError(t, postgres.NewOutboxWorker(db, pub, "ex.domain.market", quietLogger()).ProcessBatch(ctx))

	byKey := map[string][]pubCall{}
	for _, c := range pub.snapshot() {
		byKey[c.routingKey] = append(byKey[c.routingKey], c)
	}
	require.Len(t, byKey[erasure.ConfirmationRoutingKey], 1)
	c := byKey[erasure.ConfirmationRoutingKey][0]
	assert.Equal(t, erasure.ConfirmationExchange, c.exchange)
	assert.Nil(t, c.user)
	assert.Nil(t, c.userID)
	assert.Nil(t, c.correlation)
	require.Len(t, byKey["evt.qual.checked"], 2, "the staff row and another customer's, nothing of the erased customer")
	for _, c := range byKey["evt.qual.checked"] {
		assert.Equal(t, "ex.domain.market", c.exchange)
	}
	assert.Equal(t, domain.OutboxStatusDead, rowOf(t, db, s.pending).status)
}
