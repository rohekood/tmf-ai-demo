package wiring_test

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	kit "tmf/pkg/erasure"
	"tmf/services/customer-management/internal/domain"
	"tmf/services/customer-management/internal/infrastructure/postgres"
	"tmf/services/customer-management/internal/wiring"
)

// These tests run the whole erasure path of Customer Management against a real Postgres with the real
// migrations: the audit redaction, the outbox scrub, the completion ledger, the journal replay after a
// real restore from a dump and the void-versus-retry race.

var (
	pgContainer *tcpostgres.PostgresContainer
	connStr     string
)

func TestMain(m *testing.M) {
	ctx := context.Background()
	pg, err := tcpostgres.Run(ctx, "postgres:15",
		tcpostgres.WithDatabase("testdb"), tcpostgres.WithUsername("postgres"), tcpostgres.WithPassword("password"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).WithStartupTimeout(60*time.Second)))
	if err != nil {
		log.Fatalf("start postgres: %v", err)
	}
	pgContainer = pg
	connStr, err = pg.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		log.Fatalf("connection string: %v", err)
	}
	code := m.Run()
	_ = pg.Terminate(ctx)
	os.Exit(code)
}

func migrateUp(t *testing.T) {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	mig, err := migrate.New("file://"+filepath.Join(filepath.Dir(file), "..", "infrastructure", "postgres", "migrations"), connStr)
	require.NoError(t, err)
	defer func() { _, _ = mig.Close() }()
	if err := mig.Up(); err != nil && err != migrate.ErrNoChange {
		require.NoError(t, err)
	}
}

func openDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(gormPostgres.Open(connStr), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

// freshSchema drops everything and migrates again, so each test owns the database.
func freshSchema(t *testing.T) *gorm.DB {
	t.Helper()
	db := openDB(t)
	require.NoError(t, db.Exec(`DROP SCHEMA IF EXISTS public CASCADE; DROP SCHEMA IF EXISTS audit CASCADE; CREATE SCHEMA public`).Error)
	migrateUp(t)
	return openDB(t)
}

const (
	refKeyHex    = "abababababababababababababababababababababababababababababababab"
	ledgerKeyHex = "cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"
)

func keys(t *testing.T) *kit.Keys {
	t.Helper()
	env := map[string]string{kit.EnvRefKey: refKeyHex, kit.EnvLedgerKey: ledgerKeyHex}
	k, err := kit.LoadKeys(func(n string) string { return env[n] })
	require.NoError(t, err)
	return k
}

// memJournal is the journal bucket: it outlives the database restore, as the real one does.
type memJournal struct {
	mu      sync.Mutex
	objects map[string][]byte
	writer  *kit.Writer
}

func newJournal(k *kit.Keys) *memJournal {
	j := &memJournal{objects: map[string][]byte{}}
	j.writer = kit.NewWriter(k, j)
	return j
}

func (j *memJournal) PutIfAbsent(_ context.Context, key string, body []byte) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if _, ok := j.objects[key]; !ok {
		j.objects[key] = body
	}
	return nil
}

func (j *memJournal) List(_ context.Context, prefix string) ([]string, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	var keys []string
	for k := range j.objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	return keys, nil
}

func (j *memJournal) Get(_ context.Context, key string) ([]byte, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.objects[key], nil
}

func (j *memJournal) AppendRequest(ctx context.Context, requestID, customerID string) (kit.RequestEntry, error) {
	return j.writer.AppendRequest(ctx, requestID, customerID)
}

func (j *memJournal) AppendVoid(ctx context.Context, requestID, ref, reason, by string) (kit.VoidEntry, error) {
	return j.writer.AppendVoid(ctx, requestID, ref, reason, by)
}

func (j *memJournal) count(prefix string) int {
	keys, _ := j.List(context.Background(), prefix)
	return len(keys)
}

type env struct {
	db      *gorm.DB
	keys    *kit.Keys
	journal *memJournal
	erasure *wiring.Erasure
	tm      *postgres.TransactionManager
	repo    *postgres.CustomerRepository
}

var ctx = context.Background()

func newEnv(t *testing.T, db *gorm.DB, journal *memJournal) *env {
	t.Helper()
	k := keys(t)
	if journal == nil {
		journal = newJournal(k)
	}
	e := wiring.NewErasure(db, k, journal, []string{"account-payment", "quote"}, 7*24*time.Hour)
	return &env{db: db, keys: k, journal: journal, erasure: e, tm: postgres.NewTransactionManager(db), repo: postgres.NewCustomerRepository(db)}
}

func (e *env) createCustomer(t *testing.T, id, name, email string) {
	t.Helper()
	pub := postgres.NewOutboxPublisher(e.erasure.Outbox)
	require.NoError(t, e.tm.RunInTransaction(context.WithValue(ctx, domain.UserContextKey, "creator"), func(ctx context.Context) error {
		c := &domain.Customer{
			ID: id, Name: name, Status: domain.CustomerStatusActive, PartyID: "party-" + id, PartyType: "Individual",
			ContactMediums: []domain.ContactMedium{{MediumType: "Email", Value: email, Street1: "1 Secret Street " + id, City: "Hidden " + id}},
			PaymentMethods: []domain.PaymentMethod{{Type: "card", Token: "tok_" + id}},
		}
		if err := e.repo.CreateCustomer(ctx, c); err != nil {
			return err
		}
		return pub.Publish(ctx, "evt.customer.created", c)
	}))
}

func (e *env) requestedBy(t *testing.T, requestID string) string {
	t.Helper()
	var by string
	require.NoError(t, e.db.Raw(`SELECT requested_by FROM erasure_requests WHERE request_id = ?`, requestID).Scan(&by).Error)
	return by
}

func (e *env) count(t *testing.T, query string, args ...any) int64 {
	t.Helper()
	var n int64
	require.NoError(t, e.db.Raw(query, args...).Scan(&n).Error)
	return n
}

func (e *env) customerExists(t *testing.T, id string) bool {
	return e.count(t, `SELECT count(*) FROM customers WHERE id = ?`, id) == 1
}

func (e *env) state(t *testing.T, requestID string) domain.ErasureState {
	got, err := e.erasure.Store.Get(ctx, requestID)
	require.NoError(t, err)
	return got.State
}

func TestErasureEndToEnd(t *testing.T) {
	e := newEnv(t, freshSchema(t), nil)
	e.createCustomer(t, "cust-erase", "Eve Erasable", "eve@example.org")
	e.createCustomer(t, "cust-keep", "Kim Keeper", "kim@example.org")
	svc := e.erasure.Service

	requestID, err := svc.Record(ctx, "cust-erase", "operator-7")
	require.NoError(t, err)
	assert.Equal(t, domain.ErasureCommitted, e.state(t, requestID))
	assert.True(t, e.customerExists(t, "cust-erase"), "recording the intent deletes nothing")
	assert.Zero(t, e.journal.count(kit.RequestPrefix), "and writes no journal entry")

	require.NoError(t, svc.Process(ctx, requestID))

	// The customer and its children are gone.
	assert.False(t, e.customerExists(t, "cust-erase"))
	assert.Zero(t, e.count(t, `SELECT count(*) FROM contact_mediums WHERE customer_id = 'cust-erase'`))
	assert.True(t, e.customerExists(t, "cust-keep"))
	// The journal holds the request, signed and readable by the replay.
	set, err := kit.NewReader(e.keys, e.journal, nil).Replay(ctx)
	require.NoError(t, err)
	require.Len(t, set.Requests, 1)
	assert.Equal(t, "cust-erase", set.Requests[0].CustomerID)
	// The completion ledger, with the intent, never the clear id.
	assert.Equal(t, domain.ErasureDeleted, e.state(t, requestID))
	assert.Zero(t, e.count(t, `SELECT count(*) FROM erasure_requests WHERE to_jsonb(erasure_requests)::text LIKE '%cust-erase%'`), "the ledger holds no clear id")

	// No audit row, anywhere, keeps a personal value of the erased customer or its id.
	for _, needle := range []string{"cust-erase", "Eve Erasable", "eve@example.org", "1 Secret Street cust-erase", "Hidden cust-erase", "tok_cust-erase", "party-cust-erase"} {
		assert.Zero(t, e.count(t, `SELECT count(*) FROM audit.logged_actions WHERE original_data::text LIKE ? OR new_data::text LIKE ? OR query LIKE ?`,
			"%"+needle+"%", "%"+needle+"%", "%"+needle+"%"), "audit rows keep %q", needle)
	}
	assert.NotZero(t, e.count(t, `SELECT count(*) FROM audit.logged_actions WHERE new_data->>'id' = 'cust-keep'`), "other customers' audit rows are untouched")
	assert.NotZero(t, e.count(t, `SELECT count(*) FROM audit.logged_actions WHERE user_name = 'creator' AND table_name = 'customers' AND original_data->>'redacted' IS NULL AND new_data->>'redacted' = 'true'`),
		"who did what and when is kept, redacted")
	assert.Zero(t, e.count(t, `SELECT count(*) FROM audit.logged_actions WHERE user_name = 'operator-7'`), "the requester's id is audited nowhere")
	assert.NotZero(t, e.count(t, `SELECT count(*) FROM audit.logged_actions WHERE user_name = 'system.customer-management' AND table_name = 'customers' AND action = 'D'`),
		"the delete is attributed to the system user")
	assert.EqualValues(t, domain.RequesterStaff, e.requestedBy(t, requestID))

	// The outbox: the created event is scrubbed and will never be relayed; the deleted event is pending.
	assert.EqualValues(t, 1, e.count(t, `SELECT count(*) FROM outbox_events WHERE routing_key = 'evt.customer.created' AND status = 'DEAD' AND payload = '{"redacted": true}'::jsonb`))
	assert.EqualValues(t, 1, e.count(t, `SELECT count(*) FROM outbox_events WHERE routing_key = 'evt.customer.created' AND status = 'PENDING' AND payload->>'id' = 'cust-keep'`))
	assert.EqualValues(t, 1, e.count(t, `SELECT count(*) FROM outbox_events WHERE routing_key = 'evt.customer.deleted' AND status = 'PENDING' AND payload->>'id' = 'cust-erase'`))
	assert.Zero(t, e.count(t, `SELECT count(*) FROM outbox_events WHERE payload::text LIKE '%Eve%' OR payload::text LIKE '%eve@example.org%'`))

	// Confirmations complete the request once every expected service reported.
	confirm := func(service string) {
		c, err := kit.NewConfirmation(e.keys, service, "cust-erase", kit.OutcomeErased, time.Now(), nil)
		require.NoError(t, err)
		body, err := c.Payload()
		require.NoError(t, err)
		require.NoError(t, svc.ConfirmationHandler()(ctx, body))
	}
	confirm("account-payment")
	assert.Equal(t, domain.ErasureDeleted, e.state(t, requestID))
	confirm("quote")
	assert.Equal(t, domain.ErasureCompleted, e.state(t, requestID))

	// A repeated command for the erased customer (a redelivery after a lost reply) answers with the
	// request that erased it: no second request, no second entry.
	again, err := svc.Record(ctx, "cust-erase", "operator-7")
	require.NoError(t, err)
	assert.Equal(t, requestID, again)
	require.NoError(t, svc.Process(ctx, again))
	assert.Equal(t, 1, e.journal.count(kit.RequestPrefix))
	assert.EqualValues(t, 1, e.count(t, `SELECT count(*) FROM erasure_requests`))
	_, err = svc.Record(ctx, "never-existed", "operator-7")
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestACrashAfterTheJournalAppendIsCompletedByTheRetry(t *testing.T) {
	e := newEnv(t, freshSchema(t), nil)
	e.createCustomer(t, "cust-1", "Crash Test", "c@example.org")
	requestID, err := e.erasure.Service.Record(ctx, "cust-1", "operator")
	require.NoError(t, err)
	// The caller appended the entry and died before the delete transaction.
	_, err = e.journal.AppendRequest(ctx, requestID, "cust-1")
	require.NoError(t, err)
	require.True(t, e.customerExists(t, "cust-1"))

	n, err := e.erasure.Service.RunPending(ctx)

	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.False(t, e.customerExists(t, "cust-1"), "the retry finished the erasure independent of the caller")
	assert.Equal(t, domain.ErasureDeleted, e.state(t, requestID))
	assert.Equal(t, 1, e.journal.count(kit.RequestPrefix), "the append is idempotent")
	n, err = e.erasure.Service.RunPending(ctx)
	require.NoError(t, err)
	assert.Zero(t, n, "nothing is left to retry")
}

func TestAnUnreachableJournalFailsTheRequestAndKeepsTheCustomer(t *testing.T) {
	db := freshSchema(t)
	k := keys(t)
	e := wiring.NewErasure(db, k, failingJournal{}, []string{"quote"}, time.Hour)
	env := newEnv(t, db, nil)
	env.createCustomer(t, "cust-1", "Name", "n@example.org")
	requestID, err := e.Service.Record(ctx, "cust-1", "operator")
	require.NoError(t, err)

	err = e.Service.Process(ctx, requestID)

	require.ErrorContains(t, err, "journal unreachable")
	assert.True(t, env.customerExists(t, "cust-1"), "nothing is deleted before the entry is confirmed")
	got, err := e.Store.Get(ctx, requestID)
	require.NoError(t, err)
	assert.Equal(t, domain.ErasureCommitted, got.State)
	assert.Equal(t, 1, got.Attempts)
	assert.Contains(t, got.LastError, "journal unreachable", "the operator sees why it is pending")
	pending, overdue, err := e.Store.Counts(ctx, 72*time.Hour)
	require.NoError(t, err)
	assert.Equal(t, 1, pending)
	assert.Zero(t, overdue)
}

type failingJournal struct{}

func (failingJournal) AppendRequest(context.Context, string, string) (kit.RequestEntry, error) {
	return kit.RequestEntry{}, fmt.Errorf("journal unreachable")
}

func (failingJournal) AppendVoid(context.Context, string, string, string, string) (kit.VoidEntry, error) {
	return kit.VoidEntry{}, fmt.Errorf("journal unreachable")
}

func TestARefusedRequestIsVoidedAndReplayedAsNothing(t *testing.T) {
	e := newEnv(t, freshSchema(t), nil)
	e.createCustomer(t, "cust-1", "Name", "n@example.org")
	requestID, err := e.erasure.Service.Record(ctx, "cust-1", "operator")
	require.NoError(t, err)
	// Another path deleted the customer between the intent and the delete.
	require.NoError(t, e.tm.RunInTransaction(ctx, func(ctx context.Context) error { return e.repo.DeleteCustomer(ctx, "cust-1") }))

	require.NoError(t, e.erasure.Service.Process(ctx, requestID))

	assert.Equal(t, domain.ErasureVoided, e.state(t, requestID))
	assert.Equal(t, 1, e.journal.count(kit.VoidPrefix))
	set, err := kit.NewReader(e.keys, e.journal, nil).Replay(ctx)
	require.NoError(t, err)
	assert.Empty(t, set.Requests)
	assert.Len(t, set.Voided, 1)
}

func TestOperatorVoidAndTheRaceWithTheRetry(t *testing.T) {
	e := newEnv(t, freshSchema(t), nil)
	e.createCustomer(t, "cust-void", "Name", "n@example.org")
	voidID, err := e.erasure.Service.Record(ctx, "cust-void", "operator")
	require.NoError(t, err)

	require.NoError(t, e.erasure.Service.Void(ctx, voidID, "requested in error", "op-1", "op-2"))

	got, err := e.erasure.Store.Get(ctx, voidID)
	require.NoError(t, err)
	assert.Equal(t, domain.ErasureVoided, got.State)
	assert.Equal(t, "requested in error", got.VoidReason)
	assert.Equal(t, "op-2", got.VoidApprovedBy)
	assert.NotZero(t, e.count(t, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'erasure_requests' AND user_name = 'op-1'`), "the void is audited under the operator")
	require.NoError(t, e.erasure.Service.Process(ctx, voidID), "the retry meets a voided request and does nothing")
	assert.True(t, e.customerExists(t, "cust-void"))

	// The race: a void and a retry at the same time. Exactly one wins, and the journal agrees.
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("race-%d", i)
		e.createCustomer(t, id, "Name", "n@example.org")
		reqID, err := e.erasure.Service.Record(ctx, id, "operator")
		require.NoError(t, err)
		_, err = e.journal.AppendRequest(ctx, reqID, id)
		require.NoError(t, err)
		var wg sync.WaitGroup
		var processErr, voidErr error
		wg.Add(2)
		go func() { defer wg.Done(); processErr = e.erasure.Service.Process(ctx, reqID) }()
		go func() {
			defer wg.Done()
			voidErr = e.erasure.Service.Void(ctx, reqID, "race", "op-1", "op-2")
		}()
		wg.Wait()
		require.NoError(t, processErr)
		switch e.state(t, reqID) {
		case domain.ErasureDeleted:
			assert.ErrorIs(t, voidErr, kit.ErrDeleteCommitted, "a late void is refused")
			assert.False(t, e.customerExists(t, id))
		case domain.ErasureVoided:
			assert.NoError(t, voidErr)
			assert.True(t, e.customerExists(t, id), "a voided request never deleted anyone")
		default:
			t.Fatalf("request %s is neither deleted nor voided", reqID)
		}
	}
}

// dump and restore use the tools of the postgres image, as an operator would: pg_dump before the
// erasure, pg_restore --clean after it (docs/BACKUP_RESTORE.md).
func execInContainer(t *testing.T, cmd string) {
	t.Helper()
	code, out, err := pgContainer.Exec(ctx, []string{"sh", "-c", cmd})
	require.NoError(t, err)
	body := ""
	if out != nil {
		b := make([]byte, 4096)
		n, _ := out.Read(b)
		body = string(b[:n])
	}
	require.Zero(t, code, "%s: %s", cmd, body)
}

func TestReplayAfterARealRestoreFromADumpTakenBeforeTheErasure(t *testing.T) {
	db := freshSchema(t)
	e := newEnv(t, db, nil)
	e.createCustomer(t, "cust-erased", "Restored Eve", "eve@example.org")
	e.createCustomer(t, "cust-kept", "Kim", "kim@example.org")
	e.createCustomer(t, "cust-voided", "Voided Vic", "vic@example.org")
	execInContainer(t, "pg_dump -U postgres -Fc -f /tmp/before.dump testdb")

	// After the backup: one customer is erased, one request is voided, and both are journaled.
	erased, err := e.erasure.Service.Record(ctx, "cust-erased", "operator")
	require.NoError(t, err)
	require.NoError(t, e.erasure.Service.Process(ctx, erased))
	voided, err := e.erasure.Service.Record(ctx, "cust-voided", "operator")
	require.NoError(t, err)
	_, err = e.journal.AppendRequest(ctx, voided, "cust-voided")
	require.NoError(t, err)
	require.NoError(t, e.erasure.Service.Void(ctx, voided, "mistake", "op-1", "op-2"))
	require.False(t, e.customerExists(t, "cust-erased"))

	// The restore rolls the database back: the customer is back and so is every trace the erasure left in it.
	sqlDB, err := db.DB()
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())
	execInContainer(t, "pg_restore -U postgres -d testdb --clean --if-exists /tmp/before.dump")
	restored := newEnv(t, openDB(t), e.journal)
	require.True(t, restored.customerExists(t, "cust-erased"), "the restore brought the erased customer back")
	require.Zero(t, restored.count(t, `SELECT count(*) FROM erasure_requests`), "and rolled the completion ledger back")

	// The replay: read the journal, skip the voided request, re-erase the other one.
	set, err := kit.NewReader(restored.keys, restored.journal, nil).Replay(ctx)
	require.NoError(t, err)
	require.Len(t, set.Requests, 1)
	require.Len(t, set.Voided, 1)
	ids, err := restored.erasure.Service.ReplayAll(ctx, set)
	require.NoError(t, err)

	assert.Equal(t, []string{erased}, ids)
	assert.False(t, restored.customerExists(t, "cust-erased"), "the erased customer is gone again")
	assert.True(t, restored.customerExists(t, "cust-voided"), "a voided request is skipped")
	assert.True(t, restored.customerExists(t, "cust-kept"))
	assert.Equal(t, domain.ErasureDeleted, restored.state(t, erased), "the ledger row is back, waiting for the confirmations")
	assert.EqualValues(t, 1, restored.count(t, `SELECT count(*) FROM outbox_events WHERE routing_key = 'evt.customer.deleted' AND payload->>'id' = 'cust-erased' AND status = 'PENDING'`),
		"every consumer is asked to erase again")
	assert.Zero(t, restored.count(t, `SELECT count(*) FROM audit.logged_actions WHERE original_data::text LIKE '%eve@example.org%' OR new_data::text LIKE '%eve@example.org%'`),
		"the restored audit copies are redacted again")
	assert.Zero(t, restored.count(t, `SELECT count(*) FROM outbox_events WHERE payload::text LIKE '%eve@example.org%'`), "so is the restored outbox")

	// The command waits for the confirmations: it returns once every expected service confirmed.
	done := make(chan []string, 1)
	go func() {
		left, _ := restored.erasure.Service.WaitComplete(ctx, ids, 20*time.Millisecond)
		done <- left
	}()
	for _, service := range []string{"account-payment", "quote"} {
		c, err := kit.NewConfirmation(restored.keys, service, "cust-erased", kit.OutcomeErased, time.Now(), nil)
		require.NoError(t, err)
		require.NoError(t, restored.erasure.Service.Confirm(ctx, c))
	}
	select {
	case left := <-done:
		assert.Empty(t, left)
	case <-time.After(10 * time.Second):
		t.Fatal("the replay did not see the confirmations")
	}

	// Replaying again is safe (idempotent): the customer stays gone and the ledger is reset for the new round.
	_, err = restored.erasure.Service.ReplayAll(ctx, set)
	require.NoError(t, err)
	assert.Equal(t, domain.ErasureDeleted, restored.state(t, erased))
}

func TestReplayWithoutTheLedgerKeyAfterARealRestore(t *testing.T) {
	db := freshSchema(t)
	e := newEnv(t, db, nil)
	e.createCustomer(t, "cust-erased", "Eve", "eve@example.org")
	e.createCustomer(t, "cust-kept", "Kim", "kim@example.org")
	execInContainer(t, "pg_dump -U postgres -Fc -f /tmp/lostkey.dump testdb")
	erased, err := e.erasure.Service.Record(ctx, "cust-erased", "operator")
	require.NoError(t, err)
	require.NoError(t, e.erasure.Service.Process(ctx, erased))
	sqlDB, _ := db.DB()
	require.NoError(t, sqlDB.Close())
	execInContainer(t, "pg_restore -U postgres -d testdb --clean --if-exists /tmp/lostkey.dump")

	// ERASURE_LEDGER_KEY is lost: only the ref key is left.
	consumerOnly, err := kit.LoadConsumerKeys(func(n string) string { return map[string]string{kit.EnvRefKey: refKeyHex}[n] })
	require.NoError(t, err)
	restoredDB := openDB(t)
	replayer := wiring.NewErasure(restoredDB, consumerOnly, failingJournal{}, []string{"quote"}, time.Hour)

	ids, skipped, _, err := replayer.Service.ReplayWithoutLedgerKey(ctx, e.journal)

	require.NoError(t, err)
	assert.Equal(t, []string{erased}, ids)
	assert.Empty(t, skipped)
	check := &env{db: restoredDB}
	assert.False(t, check.customerExists(t, "cust-erased"))
	assert.True(t, check.customerExists(t, "cust-kept"))
}

func TestARestoredDatabaseKeepsEveryMigrationApplied(t *testing.T) {
	e := newEnv(t, freshSchema(t), nil)
	assert.EqualValues(t, 24, e.count(t, `SELECT version FROM schema_migrations`))
	assert.False(t, e.count(t, `SELECT CASE WHEN dirty THEN 1 ELSE 0 END FROM schema_migrations`) == 1)
}

// userHeaders carry the data subject's own identifier, as a self-service request does.
func asSubject(sub string) context.Context { return context.WithValue(ctx, domain.UserContextKey, sub) }

func TestASelfServiceErasureLeavesNoTraceOfTheCustomersOwnID(t *testing.T) {
	const sub = "auth0|self-service-eve"
	e := newEnv(t, freshSchema(t), nil)
	pub := postgres.NewOutboxPublisher(e.erasure.Outbox)
	// The customer's own earlier changes (their outbox rows carry the sub in headers.user).
	e.createCustomer(t, "cust-eve", "Eve Self", "eve@example.org")
	require.NoError(t, e.tm.RunInTransaction(asSubject(sub), func(ctx context.Context) error {
		return pub.Publish(ctx, "evt.customer.updated", map[string]string{"id": "cust-eve"})
	}))
	require.NoError(t, e.db.Exec(`UPDATE outbox_events SET status = 'PUBLISHED', created_at = now() - interval '90 days' WHERE routing_key = 'evt.customer.updated'`).Error)
	var started time.Time
	require.NoError(t, e.db.Raw(`SELECT clock_timestamp()`).Scan(&started).Error)

	// The delete command arrives with X-User-ID set to the customer: the context user is the subject.
	requestID, err := e.erasure.Service.Record(asSubject(sub), "cust-eve", sub)
	require.NoError(t, err)
	require.NoError(t, e.erasure.Service.Process(asSubject(sub), requestID))

	assert.False(t, e.customerExists(t, "cust-eve"))
	// The token subject differs from the customer id, so the kind reads as staff: what matters is that
	// the ledger holds a kind and never the subject (the column is constrained to the kinds).
	assert.Contains(t, []string{domain.RequesterSelf, domain.RequesterStaff}, e.requestedBy(t, requestID), "the ledger holds the kind of requester")
	for _, needle := range []string{sub, "cust-eve"} {
		assert.Zero(t, e.count(t, `SELECT count(*) FROM erasure_requests WHERE to_jsonb(erasure_requests)::text LIKE ?`, "%"+needle+"%"),
			"no ledger column names the customer: %s", needle)
	}
	// Every audit row the erasure wrote (the ledger rows included) is attributed to the system user.
	written := e.count(t, `SELECT count(*) FROM audit.logged_actions WHERE action_tstamp_clk >= ?`, started)
	assert.NotZero(t, written)
	assert.Equal(t, written, e.count(t, `SELECT count(*) FROM audit.logged_actions WHERE action_tstamp_clk >= ? AND user_name = 'system.customer-management'`, started),
		"user_name of every audit row of the erasure is the system user")
	assert.NotZero(t, e.count(t, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'erasure_requests' AND action_tstamp_clk >= ?`, started))
	assert.Zero(t, e.count(t, `SELECT count(*) FROM audit.logged_actions WHERE action_tstamp_clk >= ? AND (original_data::text LIKE ? OR new_data::text LIKE ? OR user_name LIKE ?)`,
		started, "%"+sub+"%", "%"+sub+"%", "%"+sub+"%"))
	// No outbox row of the customer (the deleted event, the scrubbed created row, the old published
	// updated row) keeps the user header.
	assert.Zero(t, e.count(t, `SELECT count(*) FROM outbox_events WHERE headers::text LIKE '%auth0%' OR headers->>'user' IS NOT NULL OR headers::text ILIKE '%x-user-id%'`))
	assert.EqualValues(t, 1, e.count(t, `SELECT count(*) FROM outbox_events WHERE routing_key = 'evt.customer.deleted' AND payload->>'id' = 'cust-eve' AND status = 'PENDING'`))
}

func TestACustomerCreatedAgainWhileTheEarlierErasureIsStillDeletedIsErasedAgain(t *testing.T) {
	e := newEnv(t, freshSchema(t), nil)
	svc := e.erasure.Service
	e.createCustomer(t, "cust-again", "First Life", "first@example.org")
	first, err := svc.Record(ctx, "cust-again", "cust-again")
	require.NoError(t, err)
	require.NoError(t, svc.Process(ctx, first))
	require.Equal(t, domain.ErasureDeleted, e.state(t, first), "no service has confirmed yet")

	// A redelivered command while the customer is gone answers with the same request.
	redelivered, err := svc.Record(ctx, "cust-again", "cust-again")
	require.NoError(t, err)
	assert.Equal(t, first, redelivered)
	require.NoError(t, svc.Process(ctx, redelivered))

	// The same id is created again: the next delete is a new request, journaled and deleted.
	e.createCustomer(t, "cust-again", "Second Life", "second@example.org")
	second, err := svc.Record(ctx, "cust-again", "cust-again")
	require.NoError(t, err)
	require.NotEqual(t, first, second)
	require.NoError(t, svc.Process(ctx, second))

	assert.False(t, e.customerExists(t, "cust-again"), "the new customer is erased")
	assert.Equal(t, domain.ErasureDeleted, e.state(t, second))
	assert.Equal(t, 2, e.journal.count(kit.RequestPrefix), "each erasure is journaled")
	assert.EqualValues(t, 2, e.count(t, `SELECT count(*) FROM outbox_events WHERE routing_key = 'evt.customer.deleted' AND payload->>'id' = 'cust-again'`))
	assert.Zero(t, e.count(t, `SELECT count(*) FROM audit.logged_actions WHERE new_data::text LIKE '%second@example.org%' OR original_data::text LIKE '%second@example.org%'`))
}

func TestReplayLeavesACustomerCreatedAgainAfterTheErasureAlone(t *testing.T) {
	e := newEnv(t, freshSchema(t), nil)
	svc := e.erasure.Service
	e.createCustomer(t, "cust-old", "Old Life", "old@example.org")
	id, err := svc.Record(ctx, "cust-old", "cust-old")
	require.NoError(t, err)
	require.NoError(t, svc.Process(ctx, id))
	set, err := kit.NewReader(e.keys, e.journal, nil).Replay(ctx)
	require.NoError(t, err)
	require.Len(t, set.Requests, 1)

	// The same id is created again after the erasure (and then a restore replays the journal).
	e.createCustomer(t, "cust-old", "New Person", "new@example.org")
	ids, err := svc.ReplayAll(ctx, set)

	require.NoError(t, err)
	assert.Empty(t, ids, "nothing was replayed, so nothing is waited for")
	assert.True(t, e.customerExists(t, "cust-old"), "the new customer is not deleted")
	assert.EqualValues(t, 1, e.count(t, `SELECT count(*) FROM outbox_events WHERE routing_key = 'evt.customer.deleted' AND payload->>'id' = 'cust-old'`),
		"no second evt.customer.deleted")
}

// createCustomerOfParty creates a customer linked to the given party.
func (e *env) createCustomerOfParty(t *testing.T, id, partyID string) {
	t.Helper()
	require.NoError(t, e.tm.RunInTransaction(context.WithValue(ctx, domain.UserContextKey, "creator"), func(ctx context.Context) error {
		return e.repo.CreateCustomer(ctx, &domain.Customer{ID: id, Name: "Name " + id, Status: domain.CustomerStatusActive, PartyID: partyID, PartyType: "Individual"})
	}))
}

// partyCommands returns the party ids of the queued cmd.party.initiate_deletion rows.
func (e *env) partyCommands(t *testing.T) []string {
	t.Helper()
	var ids []string
	require.NoError(t, e.db.Raw(`SELECT payload->>'id' FROM outbox_events WHERE routing_key = 'cmd.party.initiate_deletion' ORDER BY id`).Scan(&ids).Error)
	return ids
}

func TestErasingTheLastCustomerOfAPersonQueuesOnePartyDeletionInTheEraseTransaction(t *testing.T) {
	e := newEnv(t, freshSchema(t), nil)
	e.createCustomerOfParty(t, "c-1", "person-1")
	e.createCustomerOfParty(t, "c-2", "person-1")
	e.createCustomerOfParty(t, "c-3", "person-3")
	svc := e.erasure.Service
	erase := func(id, actor string) {
		reqID, err := svc.Record(ctx, id, actor)
		require.NoError(t, err)
		require.NoError(t, svc.Process(ctx, reqID))
	}

	erase("c-1", "operator-7")
	assert.Empty(t, e.partyCommands(t), "another customer of the person is left: the party stays")

	erase("c-2", "c-2") // self-service
	assert.Equal(t, []string{"person-1"}, e.partyCommands(t))

	erase("c-3", "system.customer-management") // caused by a party deletion: never starts one
	assert.Equal(t, []string{"person-1"}, e.partyCommands(t))
	assert.EqualValues(t, 1, e.count(t, `SELECT count(*) FROM outbox_events WHERE routing_key = 'cmd.party.initiate_deletion' AND status = 'PENDING' AND headers->>'user' IS NULL`),
		"the command is a pending outbox row that names no user")
}

// A person whose other customers are only Closed or Suspended is erased with the last active one
// (owner decision 2026-12-31); an Active other customer keeps the party.
func TestOtherCustomersThatAreClosedOrSuspendedDoNotKeepThePerson(t *testing.T) {
	e := newEnv(t, freshSchema(t), nil)
	e.createCustomerOfParty(t, "k-1", "person-k")
	e.createCustomerOfParty(t, "k-2", "person-k")
	e.createCustomerOfParty(t, "k-3", "person-k")
	require.NoError(t, e.db.Exec(`UPDATE customers SET status = 'Closed' WHERE id = 'k-2'`).Error)
	require.NoError(t, e.db.Exec(`UPDATE customers SET status = 'Suspended' WHERE id = 'k-3'`).Error)
	svc := e.erasure.Service
	reqID, err := svc.Record(ctx, "k-1", "operator-7")
	require.NoError(t, err)
	require.NoError(t, svc.Process(ctx, reqID))
	assert.Equal(t, []string{"person-k"}, e.partyCommands(t), "no other customer is active: the person is erased too")
}

// Two customers of one person erased at the same moment: without the party lock each delete
// transaction still sees the other customer and neither queues the deletion (zero, the person stays);
// with it exactly one does, however often the race is run.
func TestTwoCustomersOfOnePersonErasedConcurrentlyStartExactlyOnePartyDeletion(t *testing.T) {
	e := newEnv(t, freshSchema(t), nil)
	svc := e.erasure.Service
	for i := 0; i < 15; i++ {
		person := fmt.Sprintf("person-%d", i)
		a, b := fmt.Sprintf("a-%d", i), fmt.Sprintf("b-%d", i)
		e.createCustomerOfParty(t, a, person)
		e.createCustomerOfParty(t, b, person)
		ra, err := svc.Record(ctx, a, "operator")
		require.NoError(t, err)
		rb, err := svc.Record(ctx, b, "operator")
		require.NoError(t, err)

		start := make(chan struct{})
		var wg sync.WaitGroup
		for _, id := range []string{ra, rb} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				assert.NoError(t, svc.Process(ctx, id))
			}()
		}
		close(start)
		wg.Wait()

		assert.EqualValues(t, 1, e.count(t, `SELECT count(*) FROM outbox_events WHERE routing_key = 'cmd.party.initiate_deletion' AND payload->>'id' = ?`, person),
			"round %d: exactly one party deletion", i)
		assert.False(t, e.customerExists(t, a))
		assert.False(t, e.customerExists(t, b))
	}
}
