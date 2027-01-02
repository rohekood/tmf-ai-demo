package postgres

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/services/party-management/internal/domain"
)

// fakeStore is a programmable attachment store: it records every call and fails the references in fail.
type fakeStore struct {
	mu     sync.Mutex
	calls  []domain.AttachmentObject
	fail   map[string]error
	onCall func()
}

func (s *fakeStore) Delete(_ context.Context, obj domain.AttachmentObject) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, obj)
	if s.onCall != nil {
		s.onCall()
	}
	return s.fail[obj.RefID]
}

func (s *fakeStore) refs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []string{}
	for _, c := range s.calls {
		out = append(out, c.RefID)
	}
	return out
}

// externalPerson creates a party whose attachments are the given external references (plus an
// internal one, which is never queued) and returns its id.
func externalPerson(t *testing.T, db *gorm.DB, marker string, refs ...string) string {
	t.Helper()
	id := uuid.NewString()
	ind := person(id, marker)
	for _, ref := range refs {
		ind.Attachments = append(ind.Attachments, domain.Attachment{ID: uuid.NewString(), Name: "scan-" + marker + ".pdf", MimeType: "application/pdf", RefType: "S3", RefID: ref})
	}
	require.NoError(t, NewPartyRepository(db, testKeys, testOutboxRetention).CreateIndividual(context.Background(), ind))
	return id
}

// resetQueue empties the queue and the confirmations of the tests before it: the database is shared.
func resetQueue(t *testing.T, db *gorm.DB) {
	t.Helper()
	require.NoError(t, db.Exec(`DELETE FROM attachment_deletions`).Error)
	require.NoError(t, db.Exec(`DELETE FROM outbox_events WHERE routing_key = ?`, erasure.ConfirmationRoutingKey).Error)
}

// makeDue moves every scheduled retry to the past, as the wait of the backoff running out would.
func makeDue(t *testing.T, db *gorm.DB) {
	t.Helper()
	require.NoError(t, db.Exec(`UPDATE attachment_deletions SET next_attempt_at = now() - interval '1 second'`).Error)
}

func TestAttachmentBackoff_DoublesAndIsCapped(t *testing.T) {
	assert.Equal(t, time.Minute, attachmentBackoff(1))
	assert.Equal(t, 2*time.Minute, attachmentBackoff(2))
	assert.Equal(t, 4*time.Minute, attachmentBackoff(3))
	assert.Equal(t, time.Hour, attachmentBackoff(7))
	assert.Equal(t, time.Hour, attachmentBackoff(500))
}

// The erase queues the external objects and does not confirm: the ledger must stay pending until the
// store has deleted them. The references are not logged and a rerun of the erase stays silent too.
func TestErasePerson_QueuesExternalObjectsAndHoldsTheConfirmation(t *testing.T) {
	db, _ := setupTestDB(t)
	resetQueue(t, db)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()
	id := externalPerson(t, db, "queued", "s3://bucket/key-one", "https://files.example/two")
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(prev)

	res, err := repo.ErasePerson(ctx, id, allStatuses...)

	require.NoError(t, err)
	assert.EqualValues(t, 2, res.Counts[externalCountKey])
	assert.Empty(t, confirmations(t, db), "no confirmation while objects are left")
	assert.True(t, ledgerHas(t, db, id), "the person is erased all the same")
	assert.EqualValues(t, 2, countOf(t, db, `SELECT count(*) FROM attachment_deletions WHERE customer_ref = ? AND deleted_at IS NULL`, testKeys.CustomerRef(id)))
	assert.NotContains(t, logs.String(), "key-one")
	assert.NotContains(t, logs.String(), "files.example")

	again, err := repo.ErasePerson(ctx, id, allStatuses...)
	require.NoError(t, err)
	assert.NotContains(t, again.Counts, externalCountKey)
	assert.Empty(t, confirmations(t, db), "a rerun does not complete the ledger either")
	assert.EqualValues(t, 2, countOf(t, db, `SELECT count(*) FROM attachment_deletions`))
}

// Internal attachments, and an external one with no reference, leave nothing to delete: the erase is
// confirmed at once, with no count.
func TestErasePerson_NoExternalObjectsConfirmsAtOnce(t *testing.T) {
	db, _ := setupTestDB(t)
	resetQueue(t, db)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	id := externalPerson(t, db, "noext")

	res, err := repo.ErasePerson(context.Background(), id, allStatuses...)

	require.NoError(t, err)
	assert.NotContains(t, res.Counts, externalCountKey)
	cs := confirmations(t, db)
	require.Len(t, cs, 1)
	assert.Equal(t, erasure.OutcomeErased, cs[0].Outcome)
	assert.EqualValues(t, 0, countOf(t, db, `SELECT count(*) FROM attachment_deletions`))
}

// The whole path: erase, delete, confirm once with the counts, rows gone, a later rerun confirms
// nothing_found.
func TestAttachmentDeleter_DeletesAndConfirmsOnce(t *testing.T) {
	db, _ := setupTestDB(t)
	resetQueue(t, db)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()
	id := externalPerson(t, db, "happy", "s3://bucket/one", "s3://bucket/two")
	_, err := repo.ErasePerson(ctx, id, allStatuses...)
	require.NoError(t, err)
	store := &fakeStore{}
	d := NewAttachmentDeleter(db, store)
	fixed := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	d.now = func() time.Time { return fixed }

	deleted, failed, err := d.Process(ctx, 10)

	require.NoError(t, err)
	assert.Equal(t, 2, deleted)
	assert.Zero(t, failed)
	assert.ElementsMatch(t, []string{"s3://bucket/one", "s3://bucket/two"}, store.refs())
	cs := confirmations(t, db)
	require.Len(t, cs, 1)
	assert.Equal(t, erasure.OutcomeErased, cs[0].Outcome)
	assert.Equal(t, testKeys.CustomerRef(id), cs[0].CustomerRef)
	assert.Equal(t, fixed, cs[0].ErasedAt)
	assert.Equal(t, map[string]int64{"external_attachments_deleted": 2, "external_attachments_left": 0}, cs[0].Counts)
	assert.EqualValues(t, 0, countOf(t, db, `SELECT count(*) FROM attachment_deletions`), "the queue keeps nothing once confirmed")

	// Nothing left to do, and a rerun of the erase confirms nothing_found (the ledger keeps the first outcome).
	deleted, failed, err = d.Process(ctx, 10)
	require.NoError(t, err)
	assert.Zero(t, deleted+failed)
	_, err = repo.ErasePerson(ctx, id, allStatuses...)
	require.NoError(t, err)
	cs = confirmations(t, db)
	require.Len(t, cs, 2)
	assert.Equal(t, erasure.OutcomeNothingFound, cs[1].Outcome)
}

// A failing store keeps the erase pending: the row is rescheduled with backoff, counted as failed,
// kept (never dropped) and retried until it succeeds, and only then is the confirmation written.
func TestAttachmentDeleter_FailureIsRetriedWithBackoffAndHoldsTheConfirmation(t *testing.T) {
	db, _ := setupTestDB(t)
	resetQueue(t, db)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()
	id := externalPerson(t, db, "retry", "s3://bucket/good", "s3://bucket/bad")
	_, err := repo.ErasePerson(ctx, id, allStatuses...)
	require.NoError(t, err)
	store := &fakeStore{fail: map[string]error{"s3://bucket/bad": errors.New("provider unavailable")}}
	d := NewAttachmentDeleter(db, store)
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(prev)

	deleted, failed, err := d.Process(ctx, 10)

	require.NoError(t, err)
	assert.Equal(t, 1, deleted)
	assert.Equal(t, 1, failed)
	assert.Empty(t, confirmations(t, db), "the erase stays pending")
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM attachment_deletions WHERE deleted_at IS NOT NULL AND ref_id IS NULL`), "a deleted object loses its reference")
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM attachment_deletions WHERE deleted_at IS NULL AND attempts = 1 AND next_attempt_at > now() + interval '30 seconds' AND ref_id = 's3://bucket/bad'`))
	assert.Contains(t, logs.String(), testKeys.CustomerRef(id))
	assert.Contains(t, logs.String(), "provider unavailable")
	assert.NotContains(t, logs.String(), "bucket/bad", "the log never names the object")

	// Not due yet: nothing is asked again.
	deleted, failed, err = d.Process(ctx, 10)
	require.NoError(t, err)
	assert.Zero(t, deleted+failed)

	// Due again, still failing: the wait doubles.
	makeDue(t, db)
	_, failed, err = d.Process(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, failed)
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM attachment_deletions WHERE attempts = 2 AND next_attempt_at > now() + interval '90 seconds'`))
	assert.Empty(t, confirmations(t, db))

	// The provider recovers.
	store.fail = nil
	makeDue(t, db)
	deleted, failed, err = d.Process(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, deleted)
	assert.Zero(t, failed)
	cs := confirmations(t, db)
	require.Len(t, cs, 1)
	assert.EqualValues(t, 2, cs[0].Counts["external_attachments_deleted"])
	assert.EqualValues(t, 0, cs[0].Counts["external_attachments_left"])
}

// limit bounds a batch; a cancelled context stops before the next object and before anything starts.
func TestAttachmentDeleter_LimitAndCancellation(t *testing.T) {
	db, _ := setupTestDB(t)
	resetQueue(t, db)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()
	id := externalPerson(t, db, "limit", "s3://b/1", "s3://b/2", "s3://b/3")
	_, err := repo.ErasePerson(ctx, id, allStatuses...)
	require.NoError(t, err)
	store := &fakeStore{}
	d := NewAttachmentDeleter(db, store)

	deleted, _, err := d.Process(ctx, 1)
	require.NoError(t, err)
	assert.Equal(t, 1, deleted)
	assert.Empty(t, confirmations(t, db))

	// The shutdown arrives while the first of the remaining two is being deleted: the second is left.
	cctx, cancel := context.WithCancel(ctx)
	store.onCall = cancel
	deleted, _, err = d.Process(cctx, 10)
	require.NoError(t, err, "a shutdown is not an error")
	assert.Equal(t, 1, deleted)
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM attachment_deletions WHERE deleted_at IS NULL`))

	_, _, err = d.Process(cctx, 10)
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, confirmations(t, db))

	store.onCall = nil
	deleted, _, err = d.Process(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, deleted)
	assert.Len(t, confirmations(t, db), 1)
}

// confirmOne re-checks under the lock: an erase another replica confirmed (no rows) or that still has
// an object left is not confirmed.
func TestAttachmentDeleter_ConfirmOneChecksAgain(t *testing.T) {
	db, _ := setupTestDB(t)
	resetQueue(t, db)
	d := NewAttachmentDeleter(db, &fakeStore{})
	ref := testKeys.CustomerRef(uuid.NewString())

	require.NoError(t, db.Transaction(func(tx *gorm.DB) error { return d.confirmOne(tx, ref) }))
	require.NoError(t, db.Exec(`INSERT INTO attachment_deletions (id, customer_ref, ref_type, ref_id) VALUES (?, ?, 'S3', 'k')`, uuid.NewString(), ref).Error)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error { return d.confirmOne(tx, ref) }))

	assert.Empty(t, confirmations(t, db))
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM attachment_deletions WHERE customer_ref = ?`, ref))
}

// The queue's check constraint keeps a reference on an undeleted row and none on a deleted one.
func TestAttachmentDeletions_ReferenceLivesExactlyUntilDeleted(t *testing.T) {
	db, _ := setupTestDB(t)
	resetQueue(t, db)
	assert.Error(t, db.Exec(`INSERT INTO attachment_deletions (id, customer_ref, ref_type, ref_id, deleted_at) VALUES (?, 'r', 'S3', 'k', now())`, uuid.NewString()).Error)
	assert.Error(t, db.Exec(`INSERT INTO attachment_deletions (id, customer_ref, ref_type) VALUES (?, 'r', 'S3')`, uuid.NewString()).Error)
}

// Every statement of the deleter can fail; a failure is an error, rolls its batch back and never
// confirms or drops an object.
func TestAttachmentDeleter_FailuresAreErrors(t *testing.T) {
	db, _ := setupTestDB(t)
	resetQueue(t, db)
	f := newFaultDB(t)
	ctx := context.Background()
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)

	faults := map[string]struct {
		x    fault
		fail bool // a store failure is needed to reach the statement
	}{
		"claim":           {x: fault{op: "query", sql: "FOR UPDATE SKIP LOCKED"}},
		"record deleted":  {x: fault{op: "raw", sql: "SET deleted_at = now()"}},
		"record failure":  {x: fault{op: "raw", sql: "SET attempts = $1"}, fail: true},
		"find completed":  {x: fault{op: "query", sql: "bool_and"}},
		"lock the person": {x: fault{op: "raw", sql: "pg_advisory_xact_lock"}},
		"count":           {x: fault{op: "query", sql: "FILTER (WHERE deleted_at IS NULL)"}},
		"store confirm":   {x: fault{op: "create", table: "outbox_events"}},
		"remove the rows": {x: fault{op: "raw", sql: "DELETE FROM attachment_deletions"}},
	}
	for name, c := range faults {
		t.Run(name, func(t *testing.T) {
			defer f.disarm()
			resetQueue(t, db)
			id := externalPerson(t, db, "fault"+uuid.NewString()[:8], "s3://b/fault")
			_, err := repo.ErasePerson(ctx, id, allStatuses...)
			require.NoError(t, err)
			store := &fakeStore{}
			if c.fail {
				store.fail = map[string]error{"s3://b/fault": errors.New("down")}
			}
			f.arm(c.x)

			_, _, err = NewAttachmentDeleter(f.DB, store).Process(ctx, 10)

			require.ErrorIs(t, err, errInjected)
			f.disarm()
			switch name {
			case "find completed", "lock the person", "count", "store confirm", "remove the rows":
				// The object was deleted and the batch committed; only the confirmation failed, and a later
				// pass writes it.
				assert.Empty(t, confirmations(t, db))
				_, _, err = NewAttachmentDeleter(db, store).Process(ctx, 10)
				require.NoError(t, err)
				assert.Len(t, confirmations(t, db), 1)
			default:
				assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM attachment_deletions WHERE deleted_at IS NULL AND attempts = 0`), "the batch rolled back")
			}
		})
	}
}

type fakeSweeper struct {
	deleted, failed int
	err             error
	calls           chan struct{}
}

func (s *fakeSweeper) Process(context.Context, int) (int, int, error) {
	select {
	case s.calls <- struct{}{}:
	default:
	}
	return s.deleted, s.failed, s.err
}

func TestAttachmentDeletionWorker_BatchLogsAndStartStops(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(prev)

	w := &AttachmentDeletionWorker{sweeper: &fakeSweeper{deleted: 2, failed: 1}, batchSize: 5}
	w.processBatch(context.Background())
	assert.Contains(t, logs.String(), "external attachment objects processed")

	logs.Reset()
	w.sweeper = &fakeSweeper{}
	w.processBatch(context.Background())
	assert.Empty(t, logs.String(), "an idle tick is silent")

	w.sweeper = &fakeSweeper{err: errors.New("db down")}
	w.processBatch(context.Background())
	assert.Contains(t, logs.String(), "Error processing attachment deletions")

	sweeper := &fakeSweeper{calls: make(chan struct{}, 1)}
	started := &AttachmentDeletionWorker{sweeper: sweeper, batchSize: 5, pollInterval: 5 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { started.Start(ctx); close(done) }()
	select {
	case <-sweeper.calls:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker never ticked")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker did not stop")
	}
	assert.NotNil(t, NewAttachmentDeletionWorker(NewAttachmentDeleter(nil, &fakeStore{})))
}
