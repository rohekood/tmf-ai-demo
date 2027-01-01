package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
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
	"tmf/pkg/erasure/s3journal"
	"tmf/services/customer-management/internal/domain"
	"tmf/services/customer-management/internal/infrastructure/postgres"
	"tmf/services/customer-management/internal/wiring"
)

var connStr string

func TestMain(m *testing.M) {
	ctx := context.Background()
	pg, err := tcpostgres.Run(ctx, "postgres:15",
		tcpostgres.WithDatabase("testdb"), tcpostgres.WithUsername("postgres"), tcpostgres.WithPassword("password"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).WithStartupTimeout(60*time.Second)))
	if err != nil {
		log.Fatalf("start postgres: %v", err)
	}
	connStr, err = pg.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		log.Fatalf("connection string: %v", err)
	}
	_, file, _, _ := runtime.Caller(0)
	mig, err := migrate.New("file://"+filepath.Join(filepath.Dir(file), "..", "..", "internal", "infrastructure", "postgres", "migrations"), connStr)
	if err != nil {
		log.Fatalf("migrate: %v", err)
	}
	if err := mig.Up(); err != nil {
		log.Fatalf("migrate up: %v", err)
	}
	code := m.Run()
	_ = pg.Terminate(ctx)
	os.Exit(code)
}

const (
	refKeyHex    = "abababababababababababababababababababababababababababababababab"
	ledgerKeyHex = "cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"
)

func testEnv(extra map[string]string) func(string) string {
	m := map[string]string{
		"APP_ENV": "test", "POSTGRES_URL": connStr, kit.EnvRefKey: refKeyHex, kit.EnvLedgerKey: ledgerKeyHex,
		"ERASURE_JOURNAL_ENDPOINT": "127.0.0.1:1", "ERASURE_JOURNAL_BUCKET": "journal",
		"ERASURE_JOURNAL_ACCESS_KEY": "append-only", "ERASURE_JOURNAL_SECRET_KEY": "secret",
	}
	for k, v := range extra {
		m[k] = v
	}
	return func(k string) string { return m[k] }
}

type memJournal struct {
	mu      sync.Mutex
	objects map[string][]byte
	listErr error
}

func (j *memJournal) List(_ context.Context, prefix string) ([]string, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.listErr != nil {
		return nil, j.listErr
	}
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

func (j *memJournal) PutIfAbsent(_ context.Context, key string, body []byte) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if _, ok := j.objects[key]; !ok {
		j.objects[key] = body
	}
	return nil
}

func gormDB(t *testing.T) *gorm.DB {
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

func useSeams(t *testing.T) *memJournal {
	t.Helper()
	j := &memJournal{objects: map[string][]byte{}}
	oldDB, oldJournal, oldRetry := openDB, openJournal, defaultRetry
	openDB = func(string) (*gorm.DB, error) { return gormDB(t), nil }
	openJournal = func(s3journal.Config) (kit.ObjectReader, error) { return j, nil }
	defaultRetry = 10 * time.Millisecond
	t.Cleanup(func() { openDB, openJournal, defaultRetry = oldDB, oldJournal, oldRetry })
	return j
}

func testKeys(t *testing.T) *kit.Keys {
	t.Helper()
	k, err := kit.LoadKeys(testEnv(nil))
	require.NoError(t, err)
	return k
}

var seq atomic.Int64

// journaled creates a customer (as if restored from a backup) and the journal entry of its erasure
// request, which a replay must re-erase. It returns the request id.
func journaled(t *testing.T, j *memJournal, customerID string) string {
	t.Helper()
	db := gormDB(t)
	tm := postgres.NewTransactionManager(db)
	repo := postgres.NewCustomerRepository(db)
	require.NoError(t, tm.RunInTransaction(context.Background(), func(ctx context.Context) error {
		return repo.CreateCustomer(ctx, &domain.Customer{ID: customerID, Name: "N " + customerID, Status: domain.CustomerStatusActive, PartyID: "p-" + customerID, PartyType: "Individual"})
	}))
	requestID := fmt.Sprintf("req-%s-%d", customerID, seq.Add(1))
	_, err := kit.NewWriter(testKeys(t), j).AppendRequest(context.Background(), requestID, customerID)
	require.NoError(t, err)
	return requestID
}

func customerExists(t *testing.T, id string) bool {
	var n int64
	require.NoError(t, gormDB(t).Raw(`SELECT count(*) FROM customers WHERE id = ?`, id).Scan(&n).Error)
	return n == 1
}

// confirmWhenRowAppears plays the other services: it confirms the request as soon as the replay put its row back.
func confirmWhenRowAppears(t *testing.T, requestID, customerID string, services ...string) {
	t.Helper()
	db := gormDB(t)
	keys := testKeys(t)
	svc := wiring.NewErasure(db, keys, readOnlyJournal{}, services, time.Hour)
	go func() {
		for i := 0; i < 400; i++ {
			if _, err := svc.Store.Get(context.Background(), requestID); err == nil {
				for _, s := range services {
					c, _ := kit.NewConfirmation(keys, s, customerID, kit.OutcomeErased, time.Now(), nil)
					_ = svc.Service.Confirm(context.Background(), c)
				}
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
}

func runReplay(t *testing.T, env func(string) string, args ...string) (int, string) {
	t.Helper()
	var out bytes.Buffer
	code := run(context.Background(), args, env, &out)
	return code, out.String()
}

func replayEnv(extra map[string]string) func(string) string {
	m := map[string]string{"ERASURE_EXPECTED_SERVICES": "account-payment"}
	for k, v := range extra {
		m[k] = v
	}
	base := testEnv(m)
	return base
}

func TestReplayReErasesWaitsForTheConfirmationsAndExitsZero(t *testing.T) {
	j := useSeams(t)
	requestID := journaled(t, j, "replay-ok")
	confirmWhenRowAppears(t, requestID, "replay-ok", "account-payment")

	code, out := runReplay(t, replayEnv(nil), "-wait", "30s", "-poll", "10ms")

	assert.Equal(t, exitOK, code, out)
	assert.Contains(t, out, "replayed 1 erasure request(s), skipped 0 voided, ignored 0 object(s)")
	assert.Contains(t, out, "every expected service confirmed")
	assert.False(t, customerExists(t, "replay-ok"))
}

func TestReplaySkipsVoidedRequests(t *testing.T) {
	j := useSeams(t)
	voidedID := journaled(t, j, "replay-voided")
	keys := testKeys(t)
	_, err := kit.NewWriter(keys, j).AppendVoid(context.Background(), voidedID, keys.CustomerRef("replay-voided"), "mistake", "op")
	require.NoError(t, err)

	code, out := runReplay(t, replayEnv(nil), "-wait", "0")

	assert.Equal(t, exitOK, code, out)
	assert.Contains(t, out, "replayed 0 erasure request(s), skipped 1 voided")
	assert.True(t, customerExists(t, "replay-voided"), "a voided request is not replayed")
}

func TestReplayTimesOutWhenAServiceNeverConfirms(t *testing.T) {
	j := useSeams(t)
	journaled(t, j, "replay-timeout")

	code, out := runReplay(t, replayEnv(nil), "-wait", "100ms", "-poll", "10ms")

	assert.Equal(t, exitFailed, code)
	assert.Contains(t, out, "not every expected service confirmed")
	assert.False(t, customerExists(t, "replay-timeout"), "the delete itself was replayed")
}

func TestReplayWithoutWaitingReturnsAfterTheReplay(t *testing.T) {
	j := useSeams(t)
	journaled(t, j, "replay-nowait")
	code, out := runReplay(t, replayEnv(nil), "-wait", "0")
	assert.Equal(t, exitOK, code, out)
}

func TestReplayExitsThreeWhenTheJournalHoldsRejectedObjects(t *testing.T) {
	j := useSeams(t)
	j.objects[kit.RequestPrefix+"someref/some-request"] = []byte(`{"not":"signed"}`)

	code, out := runReplay(t, replayEnv(nil), "-wait", "0")
	assert.Equal(t, exitRejected, code, out)
	assert.Contains(t, out, "-accept-rejected")

	code, out = runReplay(t, replayEnv(nil), "-wait", "0", "-accept-rejected")
	assert.Equal(t, exitOK, code, out)
}

func TestReplayWithoutTheLedgerKeyMatchesTheRefs(t *testing.T) {
	j := useSeams(t)
	journaled(t, j, "replay-lost")

	env := replayEnv(map[string]string{kit.EnvLedgerKey: ""})
	code, out := runReplay(t, env, "-ledger-key-lost", "-wait", "0")

	assert.Equal(t, exitOK, code, out)
	assert.Contains(t, out, "replayed 1 erasure request(s)")
	assert.False(t, customerExists(t, "replay-lost"))
}

func TestReplayWithoutTheLedgerKeyListsTheRefsThatMatchedNoCustomer(t *testing.T) {
	j := useSeams(t)
	journaled(t, j, "replay-lost-present")
	journaled(t, j, "erased-before-backup")
	require.NoError(t, gormDB(t).Exec(`DELETE FROM customers WHERE id = 'erased-before-backup'`).Error)

	env := replayEnv(map[string]string{kit.EnvLedgerKey: ""})
	code, out := runReplay(t, env, "-ledger-key-lost", "-wait", "0")

	assert.Equal(t, exitOK, code, out)
	assert.Contains(t, out, "1 journal customer_ref(s) matched no restored customer")
	assert.Contains(t, out, "unmatched customer_ref "+testKeys(t).CustomerRef("erased-before-backup"))
	assert.NotContains(t, out, "unmatched customer_ref "+testKeys(t).CustomerRef("replay-lost-present"))
	assert.NotContains(t, out, "erased-before-backup", "only the HMAC is printed, never the id")
}

func TestReplayReportsAFailedReplay(t *testing.T) {
	j := useSeams(t)
	j.listErr = errors.New("bucket unreachable")

	code, out := runReplay(t, replayEnv(nil), "-wait", "0")
	assert.Equal(t, exitFailed, code)
	assert.Contains(t, out, "replay failed")

	code, out = runReplay(t, replayEnv(map[string]string{kit.EnvLedgerKey: ""}), "-ledger-key-lost", "-wait", "0")
	assert.Equal(t, exitFailed, code)
	assert.Contains(t, out, "replay failed")
}

func TestReplayUsageAndConfigurationErrors(t *testing.T) {
	useSeams(t)
	code, _ := runReplay(t, replayEnv(nil), "-bogus")
	assert.Equal(t, exitUsage, code)

	cases := map[string]map[string]string{
		"keys missing":    {"APP_ENV": "production", kit.EnvRefKey: "", kit.EnvLedgerKey: ""},
		"journal missing": {"ERASURE_JOURNAL_BUCKET": ""},
		"no database":     {"POSTGRES_URL": ""},
		"no expected":     {"ERASURE_EXPECTED_SERVICES": " "},
	}
	for name, extra := range cases {
		code, out := runReplay(t, replayEnv(extra), "-wait", "0")
		assert.Equal(t, exitFailed, code, name)
		assert.Contains(t, out, "erasure-replay:", name)
	}

	code, _ = runReplay(t, replayEnv(map[string]string{kit.EnvLedgerKey: "", "APP_ENV": "production", kit.EnvRefKey: ""}), "-ledger-key-lost")
	assert.Equal(t, exitFailed, code, "even the lost-key mode needs the ref key")

	openJournal = func(s3journal.Config) (kit.ObjectReader, error) { return nil, errors.New("no bucket") }
	code, out := runReplay(t, replayEnv(nil), "-wait", "0")
	assert.Equal(t, exitFailed, code)
	assert.Contains(t, out, "no bucket")

	useSeams(t)
	openDB = func(string) (*gorm.DB, error) { return nil, errors.New("db down") }
	code, out = runReplay(t, replayEnv(nil), "-wait", "0")
	assert.Equal(t, exitFailed, code)
	assert.Contains(t, out, "connect to the database: db down")
}

func TestTheReplayCredentialNeverAppends(t *testing.T) {
	_, err := readOnlyJournal{}.AppendRequest(context.Background(), "r", "c")
	assert.ErrorIs(t, err, errReadOnly)
	_, err = readOnlyJournal{}.AppendVoid(context.Background(), "r", "ref", "why", "by")
	assert.ErrorIs(t, err, errReadOnly)
}

func TestSplitServices(t *testing.T) {
	assert.Equal(t, []string{"a", "b"}, splitServices(" a, b ,,"))
	assert.Empty(t, splitServices(""))
}

func TestMainExitsWithTheRunCode(t *testing.T) {
	oldExit, oldArgs := exitFn, os.Args
	t.Cleanup(func() { exitFn, os.Args = oldExit, oldArgs })
	got := -1
	exitFn = func(code int) { got = code }
	os.Args = []string{"erasure-replay", "-bogus"}

	main()

	assert.Equal(t, exitUsage, got)
}

func TestTheDefaultSeamsOpenTheRealThings(t *testing.T) {
	db, err := openDB(connStr)
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())

	_, err = openJournal(s3journal.Config{Endpoint: "127.0.0.1:1", Bucket: "b", AccessKey: "a", SecretKey: "s", Insecure: true})
	assert.NoError(t, err)
}
