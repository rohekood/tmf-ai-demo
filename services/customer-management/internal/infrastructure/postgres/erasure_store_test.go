package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"tmf/pkg/erasure"
	"tmf/services/customer-management/internal/domain"
)

// erasureEnv returns a clean database, the transaction manager and the store.
func erasureEnv(t *testing.T) (*gorm.DB, *TransactionManager, *ErasureStore) {
	t.Helper()
	db, _ := setupTestDB(t)
	require.NoError(t, db.Exec("TRUNCATE erasure_requests").Error)
	require.NoError(t, db.Exec("TRUNCATE outbox_events").Error)
	tm := NewTransactionManager(db)
	return db, tm, NewErasureStore(db, tm)
}

func inTx(t *testing.T, tm *TransactionManager, fn func(ctx context.Context)) {
	t.Helper()
	require.NoError(t, tm.RunInTransaction(context.Background(), func(ctx context.Context) error {
		fn(ctx)
		return nil
	}))
}

func intent(id, ref string) domain.ErasureRequest {
	return domain.ErasureRequest{
		RequestID: id, CustomerRef: ref, IDEncrypted: "sealed", KeyVersion: "1", RequestedBy: domain.RequesterStaff,
		RequestedAt: time.Now().UTC().Truncate(time.Microsecond), ExpectedServices: []string{"a", "b"},
	}
}

func TestErasureStore_RecordIntentReusesTheOpenRequestOfACustomer(t *testing.T) {
	_, tm, store := erasureEnv(t)
	ctx := context.Background()
	inTx(t, tm, func(ctx context.Context) {
		got, created, err := store.RecordIntent(ctx, intent("r1", "ref-1"))
		require.NoError(t, err)
		assert.True(t, created)
		assert.Equal(t, domain.ErasureCommitted, got.State)
		assert.Equal(t, []string{"a", "b"}, got.ExpectedServices)

		again, created, err := store.RecordIntent(ctx, intent("r2", "ref-1"))
		require.NoError(t, err)
		assert.False(t, created, "the customer already has an open request")
		assert.Equal(t, "r1", again.RequestID)

		_, created, err = store.RecordIntent(ctx, intent("r3", "ref-2"))
		require.NoError(t, err)
		assert.True(t, created)
	})

	got, err := store.Get(ctx, "r1")
	require.NoError(t, err)
	assert.Equal(t, domain.RequesterStaff, got.RequestedBy)
	assert.Equal(t, "sealed", got.IDEncrypted)
	assert.Empty(t, got.Confirmations)
	_, err = store.Get(ctx, "nope")
	assert.ErrorIs(t, err, domain.ErrNotFound)

	// A deleted request is not reused: a customer that exists again (same id) needs a new one.
	inTx(t, tm, func(ctx context.Context) {
		tx, _ := WriteTx(ctx)
		require.NoError(t, tx.Exec("UPDATE erasure_requests SET state = 'deleted' WHERE request_id = 'r1'").Error)
		got, created, err := store.RecordIntent(ctx, intent("r5", "ref-1"))
		require.NoError(t, err)
		assert.True(t, created, "the earlier request is deleted, not open")
		assert.Equal(t, "r5", got.RequestID)
		assert.Equal(t, domain.ErasureCommitted, got.State)
		again, created, err := store.RecordIntent(ctx, intent("r6", "ref-1"))
		require.NoError(t, err)
		assert.False(t, created, "the new committed request is the one reused")
		assert.Equal(t, "r5", again.RequestID)
	})

	// A voided request does not block a new one for the customer.
	inTx(t, tm, func(ctx context.Context) {
		tx, _ := WriteTx(ctx)
		require.NoError(t, tx.Exec("UPDATE erasure_requests SET state = 'voided' WHERE request_id = 'r5'").Error)
		_, created, err := store.RecordIntent(ctx, intent("r4", "ref-1"))
		require.NoError(t, err)
		assert.True(t, created)
	})
}

func TestErasureStore_FindErasedReturnsTheLatestDeletedOrCompletedRequest(t *testing.T) {
	_, tm, store := erasureEnv(t)
	older, newer := intent("old", "ref-1"), intent("new", "ref-1")
	older.RequestedAt = newer.RequestedAt.Add(-time.Hour)
	inTx(t, tm, func(ctx context.Context) {
		_, _, err := store.RecordIntent(ctx, older)
		require.NoError(t, err)
		_, err = store.FindErased(ctx, "ref-1")
		assert.ErrorIs(t, err, domain.ErrNotFound, "a committed request has not erased anything")

		tx, _ := WriteTx(ctx)
		require.NoError(t, tx.Exec("UPDATE erasure_requests SET state = 'completed' WHERE request_id = 'old'").Error)
		_, _, err = store.RecordIntent(ctx, newer)
		require.NoError(t, err)
		require.NoError(t, tx.Exec("UPDATE erasure_requests SET state = 'deleted' WHERE request_id = 'new'").Error)
		got, err := store.FindErased(ctx, "ref-1")
		require.NoError(t, err)
		assert.Equal(t, "new", got.RequestID)

		require.NoError(t, tx.Exec("UPDATE erasure_requests SET state = 'voided'").Error)
		_, err = store.FindErased(ctx, "ref-1")
		assert.ErrorIs(t, err, domain.ErrNotFound, "a voided request erased nothing")
	})
}

// gormErrorLog counts the errors the gorm logger is asked to log.
type gormErrorLog struct {
	logger.Interface
	errors []string
}

func (l *gormErrorLog) LogMode(logger.LogLevel) logger.Interface { return l }
func (l *gormErrorLog) Error(_ context.Context, msg string, _ ...any) {
	l.errors = append(l.errors, msg)
}
func (l *gormErrorLog) Warn(context.Context, string, ...any) {}
func (l *gormErrorLog) Info(context.Context, string, ...any) {}
func (l *gormErrorLog) Trace(_ context.Context, _ time.Time, fc func() (string, int64), err error) {
	if err != nil {
		sql, _ := fc()
		l.errors = append(l.errors, err.Error()+": "+sql)
	}
}

func TestErasureStore_RestoreOfANewRequestLogsNoRecordNotFoundError(t *testing.T) {
	db, tm, store := erasureEnv(t)
	capture := &gormErrorLog{}
	store.db = db.Session(&gorm.Session{Logger: capture})
	require.NoError(t, tm.RunInTransaction(context.Background(), func(ctx context.Context) error {
		tx, _ := WriteTx(ctx)
		// The transaction of the context logs through the same session.
		ctx = context.WithValue(ctx, txKey{}, tx.Session(&gorm.Session{Logger: capture}))
		_, err := store.Restore(ctx, intent("quiet", "ref-quiet"))
		return err
	}))
	assert.Empty(t, capture.errors, "looking for an open request that is not there is no error")
}

func TestErasureStore_RunnableOldestFirstAndAttemptsAreCounted(t *testing.T) {
	_, tm, store := erasureEnv(t)
	ctx := context.Background()
	older, newer := intent("old", "ref-old"), intent("new", "ref-new")
	older.RequestedAt = newer.RequestedAt.Add(-time.Hour)
	inTx(t, tm, func(ctx context.Context) {
		for _, r := range []domain.ErasureRequest{newer, older} {
			_, _, err := store.RecordIntent(ctx, r)
			require.NoError(t, err)
		}
		require.NoError(t, store.RecordAttempt(ctx, "old", errors.New(strings.Repeat("x", 900))))
	})

	got, err := store.Runnable(ctx, 10)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, "old", got[0].RequestID)
	assert.Equal(t, 1, got[0].Attempts)
	assert.Len(t, got[0].LastError, 500, "the stored cause is bounded")
	assert.NotNil(t, got[0].LastAttemptAt)

	inTx(t, tm, func(ctx context.Context) {
		require.NoError(t, store.RecordAttempt(ctx, "old", nil))
	})
	one, err := store.Runnable(ctx, 1)
	require.NoError(t, err)
	assert.Len(t, one, 1)
	assert.Equal(t, 2, one[0].Attempts)
	assert.Empty(t, one[0].LastError, "a nil cause clears the reason")
}

func TestErasureStore_ConfirmationsCompleteADeletedRequest(t *testing.T) {
	_, tm, store := erasureEnv(t)
	ctx := context.Background()
	conf := domain.ErasureConfirmation{Outcome: "erased", ErasedAt: time.Now().UTC(), ReceivedAt: time.Now().UTC()}
	inTx(t, tm, func(ctx context.Context) {
		_, _, err := store.RecordIntent(ctx, intent("r1", "ref-1"))
		require.NoError(t, err)

		found, completed, err := store.AddConfirmation(ctx, "unknown-ref", "a", conf)
		require.NoError(t, err)
		assert.False(t, found)
		assert.False(t, completed)

		// Not deleted yet: the confirmation is kept but nothing completes.
		found, completed, err = store.AddConfirmation(ctx, "ref-1", "a", conf)
		require.NoError(t, err)
		assert.True(t, found)
		assert.False(t, completed)
		tx, _ := WriteTx(ctx)
		require.NoError(t, tx.Exec("UPDATE erasure_requests SET state = 'deleted'").Error)

		_, completed, err = store.AddConfirmation(ctx, "ref-1", "a", conf)
		require.NoError(t, err)
		assert.False(t, completed, "b has not confirmed")
		_, completed, err = store.AddConfirmation(ctx, "ref-1", "c", conf) // an unexpected service is recorded, not counted
		require.NoError(t, err)
		assert.False(t, completed)
		_, completed, err = store.AddConfirmation(ctx, "ref-1", "b", conf)
		require.NoError(t, err)
		assert.True(t, completed)
		_, completed, err = store.AddConfirmation(ctx, "ref-1", "b", conf) // a redelivery after completion
		require.NoError(t, err)
		assert.False(t, completed)
	})

	got, err := store.Get(ctx, "r1")
	require.NoError(t, err)
	assert.Equal(t, domain.ErasureCompleted, got.State)
	assert.NotNil(t, got.CompletedAt)
	assert.Len(t, got.Confirmations, 3)
	assert.Empty(t, got.MissingServices())
}

func TestErasureStore_NothingFoundDoesNotReplaceAnInformativeOutcome(t *testing.T) {
	_, tm, store := erasureEnv(t)
	ctx := context.Background()
	at := time.Now().UTC()
	conf := func(outcome string) domain.ErasureConfirmation {
		return domain.ErasureConfirmation{Outcome: outcome, ErasedAt: at, ReceivedAt: at}
	}
	inTx(t, tm, func(ctx context.Context) {
		_, _, err := store.RecordIntent(ctx, intent("r1", "ref-1"))
		require.NoError(t, err)
		for _, step := range []struct{ service, outcome string }{
			{"a", "retained"}, {"a", "nothing_found"}, // the redelivery keeps retained
			{"b", "nothing_found"}, {"b", "erased"}, // an informative outcome replaces nothing_found
			{"b", "nothing_found"},
			{"c", ""}, {"c", "nothing_found"}, // an empty (pre-migration) outcome is replaced
		} {
			_, _, err := store.AddConfirmation(ctx, "ref-1", step.service, conf(step.outcome))
			require.NoError(t, err)
		}
	})
	got, err := store.Get(ctx, "r1")
	require.NoError(t, err)
	assert.Equal(t, "retained", got.Confirmations["a"].Outcome)
	assert.Equal(t, "erased", got.Confirmations["b"].Outcome)
	assert.Equal(t, "nothing_found", got.Confirmations["c"].Outcome)
}

func TestErasureStore_VoidRestoreAndCounts(t *testing.T) {
	_, tm, store := erasureEnv(t)
	ctx := context.Background()
	old := intent("old", "ref-old")
	old.RequestedAt = time.Now().Add(-100 * time.Hour).UTC()
	inTx(t, tm, func(ctx context.Context) {
		for _, r := range []domain.ErasureRequest{old, intent("fresh", "ref-fresh"), intent("v", "ref-v")} {
			_, _, err := store.RecordIntent(ctx, r)
			require.NoError(t, err)
		}
		require.NoError(t, store.RecordVoid(ctx, "v", "mistake", "op-1", "op-2"))
		tx, _ := WriteTx(ctx)
		require.NoError(t, tx.Exec("UPDATE erasure_requests SET state = 'voided' WHERE request_id = 'v'").Error)
	})
	voided, err := store.Get(ctx, "v")
	require.NoError(t, err)
	assert.Equal(t, "mistake", voided.VoidReason)
	assert.Equal(t, "op-1", voided.VoidedBy)
	assert.Equal(t, "op-2", voided.VoidApprovedBy)

	pending, overdue, err := store.Counts(ctx, 72*time.Hour)
	require.NoError(t, err)
	assert.Equal(t, 2, pending, "a voided request is not pending")
	assert.Equal(t, 1, overdue)

	// Restore: a missing row is created as deleted; an existing one (here completed) is reset; an open
	// request of the same customer under another id is reused.
	inTx(t, tm, func(ctx context.Context) {
		id, err := store.Restore(ctx, intent("restored", "ref-r"))
		require.NoError(t, err)
		assert.Equal(t, "restored", id)

		tx, _ := WriteTx(ctx)
		require.NoError(t, tx.Exec(`UPDATE erasure_requests SET state = 'completed', confirmations = '{"a": {}}' WHERE request_id = 'restored'`).Error)
		id, err = store.Restore(ctx, intent("restored", "ref-r"))
		require.NoError(t, err)
		assert.Equal(t, "restored", id)

		id, err = store.Restore(ctx, intent("other-id", "ref-fresh"))
		require.NoError(t, err)
		assert.Equal(t, "fresh", id)
	})
	restored, err := store.Get(ctx, "restored")
	require.NoError(t, err)
	assert.Equal(t, domain.ErasureDeleted, restored.State)
	assert.Empty(t, restored.Confirmations, "the consumers are asked again")
	assert.Nil(t, restored.CompletedAt)
	assert.NotNil(t, restored.DeletedAt)
	_, err = store.Get(ctx, "other-id")
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestErasureStore_CustomerIDsPageInOrder(t *testing.T) {
	db, tm, store := erasureEnv(t)
	ctx := context.Background()
	repo := NewCustomerRepository(db)
	for _, id := range []string{"c3", "c1", "c2"} {
		inTx(t, tm, func(ctx context.Context) {
			require.NoError(t, repo.CreateCustomer(ctx, &domain.Customer{ID: id, Status: domain.CustomerStatusActive, PartyID: "p"}))
		})
	}
	ids, err := store.CustomerIDs(ctx, "", 2)
	require.NoError(t, err)
	assert.Equal(t, []string{"c1", "c2"}, ids)
	ids, err = store.CustomerIDs(ctx, "c2", 2)
	require.NoError(t, err)
	assert.Equal(t, []string{"c3"}, ids)
}

func TestErasureStore_WritesNeedATransaction(t *testing.T) {
	_, _, store := erasureEnv(t)
	ctx := context.Background()
	conf := domain.ErasureConfirmation{}

	_, _, err := store.RecordIntent(ctx, intent("r", "ref"))
	assert.ErrorIs(t, err, ErrNoTransaction)
	assert.ErrorIs(t, store.RecordAttempt(ctx, "r", nil), ErrNoTransaction)
	_, _, err = store.AddConfirmation(ctx, "ref", "a", conf)
	assert.ErrorIs(t, err, ErrNoTransaction)
	assert.ErrorIs(t, store.RecordVoid(ctx, "r", "x", "y", "z"), ErrNoTransaction)
	_, err = store.Restore(ctx, intent("r", "ref"))
	assert.ErrorIs(t, err, ErrNoTransaction)
	_, err = store.RedactAudit(ctx, "c", erasure.NewTombstoneID())
	assert.ErrorIs(t, err, ErrNoTransaction)
	_, err = store.ScrubOutbox(ctx, "c", time.Hour)
	assert.ErrorIs(t, err, ErrNoTransaction)
	_, err = store.StripOutboxIdentity(ctx, "c")
	assert.ErrorIs(t, err, ErrNoTransaction)
	assert.ErrorIs(t, store.LockParty(ctx, "p"), ErrNoTransaction)
	assert.ErrorIs(t, store.LockCustomer(ctx, "ref"), ErrNoTransaction)
	_, err = store.PruneLedger(ctx, time.Now())
	assert.ErrorIs(t, err, ErrNoTransaction)
}

func TestErasureStore_RedactsTheAuditCopiesAndScrubsTheOutbox(t *testing.T) {
	db, tm, store := erasureEnv(t)
	repo := NewCustomerRepository(db)
	c := fullCustomer()
	c.ID = "erase-me"
	other := fullCustomer()
	other.ID, other.Name = "keep-me", "Somebody Else"
	other.Accounts[0].ID, other.ContactMediums[0].ID = "", ""
	other.PartyID, other.ContactMediums[0].Value, other.ContactMediums[0].Street1 = "party-other", "other@x.y", "o1"
	other.Characteristics[0].Value = "o-regular"
	pub := NewOutboxPublisher(NewOutboxRepository(db))

	inTx(t, tm, func(ctx context.Context) {
		require.NoError(t, repo.CreateCustomer(ctx, c))
		require.NoError(t, pub.Publish(ctx, "evt.customer.created", c))
		require.NoError(t, repo.CreateCustomer(ctx, other))
		require.NoError(t, pub.Publish(ctx, "evt.customer.created", other))
		// A table dropped by an earlier migration: its audit copies are still there.
		tx, _ := WriteTx(ctx)
		require.NoError(t, tx.Exec(`INSERT INTO audit.logged_actions (schema_name, table_name, action, original_data, query)
			VALUES ('public', 'tax_exemptions', 'D', '{"customer_id": "erase-me", "certificate_number": "CERT-SECRET"}', 'DELETE ...')`).Error)
	})
	var secrets int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE original_data::text LIKE '%a@b.c%' OR new_data::text LIKE '%a@b.c%'`).Scan(&secrets).Error)
	require.NotZero(t, secrets, "the audit copies hold the contact before the erase")

	var redacted, scrubbed int64
	inTx(t, tm, func(ctx context.Context) {
		require.NoError(t, repo.DeleteCustomer(ctx, "erase-me"))
		var err error
		redacted, err = store.RedactAudit(ctx, "erase-me", erasure.NewTombstoneID())
		require.NoError(t, err)
		require.NoError(t, pub.Publish(ctx, "evt.customer.deleted", map[string]string{"id": "erase-me"}))
		scrubbed, err = store.ScrubOutbox(ctx, "erase-me", 7*24*time.Hour)
		require.NoError(t, err)
	})

	assert.Greater(t, redacted, int64(0))
	assert.EqualValues(t, 1, scrubbed, "the created event is scrubbed, the deleted event is kept")

	// No audit row of the customer keeps a personal value or the id.
	for _, needle := range []string{"erase-me", "a@b.c", "CERT-SECRET", "Char", "party-char", "s1", "vip"} {
		var n int64
		require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions
			WHERE original_data::text LIKE ? OR new_data::text LIKE ? OR query LIKE ?`, "%"+needle+"%", "%"+needle+"%", "%"+needle+"%").Scan(&n).Error)
		assert.Zero(t, n, "%q is in no audit row", needle)
	}
	var rows []struct {
		TableName string
		Redacted  bool
		Query     *string
	}
	require.NoError(t, db.Raw(`SELECT table_name, (new_data->>'redacted' = 'true' OR original_data->>'redacted' = 'true') AS redacted, query
		FROM audit.logged_actions WHERE table_name = 'customers' AND (new_data->>'id' LIKE 'erased-%' OR original_data->>'id' LIKE 'erased-%')`).Scan(&rows).Error)
	require.NotEmpty(t, rows, "the customer's audit rows carry the tombstone id, one per action")
	for _, r := range rows {
		assert.True(t, r.Redacted)
		assert.Nil(t, r.Query)
	}
	// The other customer's audit rows and outbox payload are untouched.
	var keptAudit, keptOutbox int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE new_data->>'id' = 'keep-me'`).Scan(&keptAudit).Error)
	assert.NotZero(t, keptAudit)
	require.NoError(t, db.Raw(`SELECT count(*) FROM outbox_events WHERE payload->>'id' = 'keep-me' AND status = 'PENDING'`).Scan(&keptOutbox).Error)
	assert.EqualValues(t, 1, keptOutbox)

	// The scrubbed row will never be relayed: DEAD, with a body that names nobody.
	var row struct {
		Status  string
		Payload string
	}
	require.NoError(t, db.Raw(`SELECT status, payload::text AS payload FROM outbox_events WHERE routing_key = 'evt.customer.created' AND status = 'DEAD'`).Scan(&row).Error)
	assert.Equal(t, "DEAD", row.Status)
	assert.JSONEq(t, `{"redacted": true}`, row.Payload)
	var deleted int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM outbox_events WHERE routing_key = 'evt.customer.deleted' AND status = 'PENDING' AND payload->>'id' = 'erase-me'`).Scan(&deleted).Error)
	assert.EqualValues(t, 1, deleted)
}

func TestErasureStore_StripOutboxIdentityDropsTheUserHeadersOfTheCustomersRowsOnly(t *testing.T) {
	db, tm, store := erasureEnv(t)
	pub := NewOutboxPublisher(NewOutboxRepository(db))
	as := func(user string) context.Context {
		return context.WithValue(context.Background(), domain.UserContextKey, user)
	}
	for _, c := range []struct{ user, key, id string }{
		{"auth0|erase-me", "evt.customer.created", "erase-me"},
		{"auth0|erase-me", "evt.customer.updated", "erase-me"},
		{"auth0|erase-me", "evt.customer.deleted", "erase-me"},
		{"auth0|other", "evt.customer.created", "keep-me"},
	} {
		require.NoError(t, tm.RunInTransaction(as(c.user), func(ctx context.Context) error {
			return pub.Publish(ctx, c.key, map[string]string{"id": c.id})
		}))
	}
	// A row published long ago and a row with no headers at all are matched too.
	require.NoError(t, db.Exec(`UPDATE outbox_events SET status = 'PUBLISHED', created_at = now() - interval '90 days' WHERE routing_key = 'evt.customer.updated'`).Error)
	require.NoError(t, db.Exec(`INSERT INTO outbox_events (id, routing_key, payload, status) VALUES (gen_random_uuid(), 'evt.customer.stateChange', '{"id": "erase-me"}', 'PENDING')`).Error)

	var n int64
	require.NoError(t, tm.RunInTransaction(context.Background(), func(ctx context.Context) error {
		var err error
		n, err = store.StripOutboxIdentity(ctx, "erase-me")
		return err
	}))

	assert.EqualValues(t, 3, n, "every row naming the customer with headers, whatever its status or age")
	var leaked int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM outbox_events WHERE payload->>'id' = 'erase-me' AND headers::text LIKE '%auth0%'`).Scan(&leaked).Error)
	assert.Zero(t, leaked)
	var kept int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM outbox_events WHERE payload->>'id' = 'keep-me' AND headers->>'user' = 'auth0|other'`).Scan(&kept).Error)
	assert.EqualValues(t, 1, kept, "the other customer's row keeps its header")

	// A failed statement aborts the transaction, and the failure is reported.
	err := tm.RunInTransaction(context.Background(), func(ctx context.Context) error {
		tx, _ := WriteTx(ctx)
		_ = tx.Exec("SELECT broken").Error
		_, err := store.StripOutboxIdentity(ctx, "erase-me")
		return err
	})
	assert.ErrorContains(t, err, "failed to strip the outbox identity headers")
}

func TestErasureStore_RedactAndScrubReportDatabaseErrors(t *testing.T) {
	_, tm, store := erasureEnv(t)
	// A failed statement aborts the transaction it ran in, so each failure has its own.
	for name, c := range map[string]func(ctx context.Context) error{
		"blank id": func(ctx context.Context) error {
			_, err := store.RedactAudit(ctx, "", erasure.NewTombstoneID())
			return err
		},
		"bad tombstone": func(ctx context.Context) error {
			_, err := store.RedactAudit(ctx, "x", "not-a-tombstone")
			return err
		},
	} {
		err := tm.RunInTransaction(context.Background(), c)
		assert.ErrorContains(t, err, "failed to redact the audit rows", name)
	}
	store.scrubCfg.Table = "nonexistent"
	err := tm.RunInTransaction(context.Background(), func(ctx context.Context) error {
		_, err := store.ScrubOutbox(ctx, "x", time.Hour)
		return err
	})
	assert.ErrorContains(t, err, "failed to scrub the outbox rows")
	store.scrubCfg = erasure.OutboxScrubConfig{Match: "no placeholder"}
	assert.ErrorContains(t, tm.RunInTransaction(context.Background(), func(ctx context.Context) error {
		_, err := store.ScrubOutbox(ctx, "x", time.Hour)
		return err
	}), "failed to render the outbox scrub")
}

func TestErasureStore_GuardRunnerLocksAndSetsTheState(t *testing.T) {
	_, tm, store := erasureEnv(t)
	ctx := context.Background()
	inTx(t, tm, func(ctx context.Context) {
		_, _, err := store.RecordIntent(ctx, intent("r1", "ref-1"))
		require.NoError(t, err)
	})

	require.NoError(t, store.InTx(ctx, func(ctx context.Context, tx erasure.StateTx) error {
		s, err := tx.LockState(ctx, "r1")
		require.NoError(t, err)
		assert.Equal(t, erasure.StateCommitted, s)
		_, err = tx.LockState(ctx, "missing")
		assert.ErrorIs(t, err, domain.ErrNotFound)
		assert.ErrorIs(t, tx.SetState(ctx, "missing", erasure.StateDeleted), domain.ErrNotFound)
		for _, st := range []erasure.State{erasure.StateDeleted, erasure.StateCompleted, erasure.StateVoided} {
			require.NoError(t, tx.SetState(ctx, "r1", st))
		}
		return nil
	}))
	got, err := store.Get(ctx, "r1")
	require.NoError(t, err)
	assert.Equal(t, domain.ErasureVoided, got.State)
	assert.NotNil(t, got.DeletedAt)
	assert.NotNil(t, got.CompletedAt)
	assert.NotNil(t, got.VoidedAt)

	// An error inside rolls the state change back.
	boom := errors.New("boom")
	err = store.InTx(ctx, func(ctx context.Context, tx erasure.StateTx) error {
		require.NoError(t, tx.SetState(ctx, "r1", erasure.StateCommitted))
		return boom
	})
	assert.ErrorIs(t, err, boom)
	got, _ = store.Get(ctx, "r1")
	assert.Equal(t, domain.ErasureVoided, got.State)
}

func TestErasureStore_ReportsDatabaseFailures(t *testing.T) {
	ctx := context.Background()
	conf := domain.ErasureConfirmation{}
	cases := map[string]struct {
		op, table string
		run       func(s *ErasureStore, ctx context.Context) error
	}{
		"insert intent": {"create", "erasure_requests", func(s *ErasureStore, ctx context.Context) error {
			_, _, err := s.RecordIntent(ctx, intent("f1", "ref-f1"))
			return err
		}},
		"get": {"query", "erasure_requests", func(s *ErasureStore, ctx context.Context) error { _, err := s.Get(ctx, "x"); return err }},
		"runnable": {"query", "erasure_requests", func(s *ErasureStore, ctx context.Context) error {
			_, err := s.Runnable(ctx, 1)
			return err
		}},
		"confirmation read": {"query", "erasure_requests", func(s *ErasureStore, ctx context.Context) error {
			_, _, err := s.AddConfirmation(ctx, "r", "a", conf)
			return err
		}},
		"counts": {"query", "none", func(s *ErasureStore, ctx context.Context) error {
			cancelled, cancel := context.WithCancel(context.Background())
			cancel()
			_, _, err := s.Counts(cancelled, time.Hour)
			return err
		}},
		"customer ids": {"query", "customers", func(s *ErasureStore, ctx context.Context) error {
			_, err := s.CustomerIDs(ctx, "", 1)
			return err
		}},
		"restore read": {"query", "erasure_requests", func(s *ErasureStore, ctx context.Context) error {
			_, err := s.Restore(ctx, intent("f2", "ref-f2"))
			return err
		}},
		"find erased": {"query", "erasure_requests", func(s *ErasureStore, ctx context.Context) error {
			_, err := s.FindErased(ctx, "r")
			return err
		}},
		"restore write": {"create", "erasure_requests", func(s *ErasureStore, ctx context.Context) error {
			_, err := s.Restore(ctx, intent("f2", "ref-f2"))
			return err
		}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			db := failingDB(t, c.op, c.table)
			store := NewErasureStore(db, NewTransactionManager(db))
			assert.Error(t, c.run(store, asTx(ctx, db)))
		})
	}

	t.Run("confirmation write", func(t *testing.T) {
		_, tm, seed := erasureEnv(t)
		inTx(t, tm, func(ctx context.Context) {
			_, _, err := seed.RecordIntent(ctx, intent("c1", "ref-c1"))
			require.NoError(t, err)
		})
		db := failingDB(t, "update", "erasure_requests")
		store := NewErasureStore(db, NewTransactionManager(db))
		_, _, err := store.AddConfirmation(asTx(ctx, db), "ref-c1", "a", conf)
		assert.ErrorContains(t, err, "failed to store the confirmation")
	})
	t.Run("intent read-back", func(t *testing.T) {
		// The conflicting insert is skipped, then the read of the open row fails.
		_, tm, seed := erasureEnv(t)
		inTx(t, tm, func(ctx context.Context) {
			_, _, err := seed.RecordIntent(ctx, intent("i1", "ref-i1"))
			require.NoError(t, err)
		})
		db := failingDB(t, "query", "erasure_requests")
		store := NewErasureStore(db, NewTransactionManager(db))
		_, _, err := store.RecordIntent(asTx(ctx, db), intent("i2", "ref-i1"))
		assert.ErrorContains(t, err, "failed to read the committed erasure request")
	})
	t.Run("lock and set state", func(t *testing.T) {
		db := failingDB(t, "query", "erasure_requests")
		_, err := stateTx{tx: db}.LockState(ctx, "x")
		assert.ErrorContains(t, err, "failed to lock the erasure request")

		db2 := failingDB(t, "update", "erasure_requests")
		assert.ErrorContains(t, stateTx{tx: db2}.SetState(ctx, "x", erasure.StateDeleted), "failed to set the erasure request state")
	})
	t.Run("an intent without expected services stores an empty list", func(t *testing.T) {
		_, tm, store := erasureEnv(t)
		r := intent("no-services", "ref-ns")
		r.ExpectedServices = nil
		inTx(t, tm, func(ctx context.Context) {
			got, _, err := store.RecordIntent(ctx, r)
			require.NoError(t, err)
			assert.Empty(t, got.ExpectedServices)
		})
	})
	t.Run("a corrupt jsonb column reads as an empty ledger entry", func(t *testing.T) {
		r := erasureRequestModel{RequestID: "x"}.toDomain()
		assert.Empty(t, r.ExpectedServices)
		assert.Empty(t, r.Confirmations)
	})
	t.Run("transaction fails", func(t *testing.T) {
		// InTx outside a working transaction manager: the begin fails on a closed pool.
		db := failingDB(t, "query", "none")
		sqlDB, _ := db.DB()
		require.NoError(t, sqlDB.Close())
		s := NewErasureStore(db, NewTransactionManager(db))
		assert.Error(t, s.InTx(ctx, func(context.Context, erasure.StateTx) error { return nil }))
	})
}

func TestErasureStore_ScrubStatementMatchesTheCustomerPayloadsAndKeepsTheDeletedEvent(t *testing.T) {
	_, _, store := erasureEnv(t)
	stmt, err := erasure.OutboxScrubStatement(store.scrubCfg)
	require.NoError(t, err)
	assert.Contains(t, stmt, "payload->>'id' = $1")
	assert.Contains(t, stmt, "routing_key = 'evt.customer.deleted'")
	assert.Contains(t, stmt, "'DEAD'")
}

// The audit redaction pseudonymises the user_name of the customer's own self-service writes
// (migration 000018, PERSONAL_DATA.md 4.8, owner decision 2026-12-29): a row written as the customer
// names the tombstone id afterwards, a staff name stays. The near-miss actor differs only in case and
// sits on a row found by its data: another user, so its name stays (an exact match, not lower()).
func TestErasureStore_RedactAuditPseudonymisesTheCustomersOwnUserNameAndKeepsOthers(t *testing.T) {
	db, tm, store := erasureEnv(t)
	repo := NewCustomerRepository(db)
	c := fullCustomer()
	c.ID = "erase-me"
	nearMiss := strings.ToUpper(c.ID)
	require.NotEqual(t, c.ID, nearMiss)
	as := func(user string) context.Context {
		return context.WithValue(context.Background(), domain.UserContextKey, user)
	}

	require.NoError(t, tm.RunInTransaction(as(c.ID), func(ctx context.Context) error { return repo.CreateCustomer(ctx, c) }))
	for _, actor := range []string{c.ID, "staff.bob", nearMiss} {
		require.NoError(t, tm.RunInTransaction(as(actor), func(ctx context.Context) error {
			return repo.PatchCustomer(ctx, c.ID, map[string]any{"name": "Renamed by " + actor})
		}))
	}
	userNames := func() []string {
		var users []string
		require.NoError(t, db.Raw(`SELECT DISTINCT user_name FROM audit.logged_actions
			WHERE table_name = 'customers' AND (new_data->>'id' = ? OR new_data->>'id' LIKE 'erased-%') ORDER BY user_name`, c.ID).Scan(&users).Error)
		return users
	}
	require.Contains(t, userNames(), c.ID, "the fixture wrote rows as the customer")

	tombstone := erasure.NewTombstoneID()
	require.NoError(t, tm.RunInTransaction(as(SystemUser), func(ctx context.Context) error {
		_, err := store.RedactAudit(ctx, c.ID, tombstone)
		return err
	}))

	assert.ElementsMatch(t, []string{tombstone, "staff.bob", nearMiss}, userNames(),
		"the customer's own writes name the tombstone; staff and the near-miss actor stay")
	var named int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, c.ID).Scan(&named).Error)
	assert.Zero(t, named)
}

func TestErasureStore_LockPartySerialisesTransactionsOfOneParty(t *testing.T) {
	_, tm, store := erasureEnv(t)
	holding, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		_ = tm.RunInTransaction(context.Background(), func(ctx context.Context) error {
			if err := store.LockParty(ctx, "party-1"); err != nil {
				return err
			}
			close(holding)
			<-release
			return nil
		})
	}()
	<-holding

	// Another party is not blocked; the same party waits until the holder commits.
	inTx(t, tm, func(ctx context.Context) { require.NoError(t, store.LockParty(ctx, "party-2")) })
	acquired := make(chan struct{})
	go func() {
		inTx(t, tm, func(ctx context.Context) { require.NoError(t, store.LockParty(ctx, "party-1")) })
		close(acquired)
	}()
	select {
	case <-acquired:
		t.Fatal("the lock of party-1 was granted while another transaction held it")
	case <-time.After(500 * time.Millisecond):
	}
	close(release)
	<-done
	select {
	case <-acquired:
	case <-time.After(10 * time.Second):
		t.Fatal("the lock of party-1 was not granted after the holder committed")
	}
}

func TestErasureStore_LockPartyReportsADatabaseError(t *testing.T) {
	_, tm, store := erasureEnv(t)
	err := tm.RunInTransaction(context.Background(), func(ctx context.Context) error {
		tx, _ := WriteTx(ctx)
		_ = tx.Exec("SELECT broken").Error // aborts the transaction
		return store.LockParty(ctx, "p")
	})
	assert.ErrorContains(t, err, "failed to lock the party")
}

func TestErasureStore_LockCustomerSerialisesTransactionsOfOneRef(t *testing.T) {
	_, tm, store := erasureEnv(t)
	holding, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		_ = tm.RunInTransaction(context.Background(), func(ctx context.Context) error {
			if err := store.LockCustomer(ctx, "ref-1"); err != nil {
				return err
			}
			close(holding)
			<-release
			return nil
		})
	}()
	<-holding

	inTx(t, tm, func(ctx context.Context) { require.NoError(t, store.LockCustomer(ctx, "ref-2")) })
	// A party lock of the same text is another lock: the namespaces do not collide.
	inTx(t, tm, func(ctx context.Context) { require.NoError(t, store.LockParty(ctx, "ref-1")) })
	acquired := make(chan struct{})
	go func() {
		inTx(t, tm, func(ctx context.Context) { require.NoError(t, store.LockCustomer(ctx, "ref-1")) })
		close(acquired)
	}()
	select {
	case <-acquired:
		t.Fatal("the lock of ref-1 was granted while another transaction held it")
	case <-time.After(500 * time.Millisecond):
	}
	close(release)
	<-done
	select {
	case <-acquired:
	case <-time.After(10 * time.Second):
		t.Fatal("the lock of ref-1 was not granted after the holder committed")
	}
}

func TestErasureStore_LockCustomerReportsADatabaseError(t *testing.T) {
	_, tm, store := erasureEnv(t)
	err := tm.RunInTransaction(context.Background(), func(ctx context.Context) error {
		tx, _ := WriteTx(ctx)
		_ = tx.Exec("SELECT broken").Error // aborts the transaction
		return store.LockCustomer(ctx, "r")
	})
	assert.ErrorContains(t, err, "failed to lock the customer")
}

func TestErasureStore_PruneLedgerDeletesOnlyEndedRequestsOlderThanTheCutoff(t *testing.T) {
	_, tm, store := erasureEnv(t)
	ctx := context.Background()
	inTx(t, tm, func(ctx context.Context) {
		for _, id := range []string{"old-completed", "new-completed", "old-voided", "new-voided", "old-committed", "old-deleted"} {
			_, _, err := store.RecordIntent(ctx, intent(id, "ref-"+id))
			require.NoError(t, err)
		}
		tx, _ := WriteTx(ctx)
		require.NoError(t, tx.Exec(`UPDATE erasure_requests SET state = 'completed',
			completed_at = CASE request_id WHEN 'old-completed' THEN now() - interval '200 days' ELSE now() END
			WHERE request_id IN ('old-completed', 'new-completed')`).Error)
		require.NoError(t, tx.Exec(`UPDATE erasure_requests SET state = 'voided',
			voided_at = CASE request_id WHEN 'old-voided' THEN now() - interval '200 days' ELSE now() END
			WHERE request_id IN ('old-voided', 'new-voided')`).Error)
		// Pending requests are never pruned, however old.
		require.NoError(t, tx.Exec(`UPDATE erasure_requests SET state = 'deleted', requested_at = now() - interval '900 days',
			deleted_at = now() - interval '900 days' WHERE request_id = 'old-deleted'`).Error)
		require.NoError(t, tx.Exec(`UPDATE erasure_requests SET requested_at = now() - interval '900 days' WHERE request_id = 'old-committed'`).Error)
	})

	var removed int64
	inTx(t, tm, func(ctx context.Context) {
		var err error
		removed, err = store.PruneLedger(ctx, time.Now().Add(-100*24*time.Hour))
		require.NoError(t, err)
	})

	assert.EqualValues(t, 2, removed)
	for id, want := range map[string]bool{"old-completed": false, "old-voided": false, "new-completed": true,
		"new-voided": true, "old-committed": true, "old-deleted": true} {
		_, err := store.Get(ctx, id)
		assert.Equal(t, want, err == nil, id)
	}
}

func TestErasureStore_PruneLedgerReportsADatabaseError(t *testing.T) {
	_, tm, store := erasureEnv(t)
	err := tm.RunInTransaction(context.Background(), func(ctx context.Context) error {
		tx, _ := WriteTx(ctx)
		_ = tx.Exec("SELECT broken").Error
		_, err := store.PruneLedger(ctx, time.Now())
		return err
	})
	assert.ErrorContains(t, err, "failed to prune the erasure ledger")
}
