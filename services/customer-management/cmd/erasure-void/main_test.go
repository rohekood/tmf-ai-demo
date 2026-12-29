package main

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"runtime"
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

// useSeams points the command at the test database and an in-memory journal.
func useSeams(t *testing.T) *memJournal {
	t.Helper()
	j := &memJournal{objects: map[string][]byte{}}
	oldDB, oldJournal := openDB, openJournal
	openDB = func(string) (*gorm.DB, error) { return gormDB(t), nil }
	openJournal = func(s3journal.Config) (kit.ObjectAppender, error) { return j, nil }
	t.Cleanup(func() { openDB, openJournal = oldDB, oldJournal })
	return j
}

// record creates a customer and its committed erasure request, as the service would.
func record(t *testing.T, id string) (requestID string, svc *wiring.Erasure) {
	t.Helper()
	db := gormDB(t)
	keys, err := kit.LoadKeys(testEnv(nil))
	require.NoError(t, err)
	j := &memJournal{objects: map[string][]byte{}}
	svc = wiring.NewErasure(db, keys, kit.NewWriter(keys, j), []string{"account-payment"}, time.Hour)
	tm := postgres.NewTransactionManager(db)
	repo := postgres.NewCustomerRepository(db)
	require.NoError(t, tm.RunInTransaction(context.Background(), func(ctx context.Context) error {
		return repo.CreateCustomer(ctx, &domain.Customer{ID: id, Name: "N " + id, Status: domain.CustomerStatusActive, PartyID: "p-" + id, PartyType: "Individual"})
	}))
	requestID, err = svc.Service.Record(context.Background(), id, "tester")
	require.NoError(t, err)
	return requestID, svc
}

func runVoid(t *testing.T, env func(string) string, args ...string) (int, string) {
	t.Helper()
	var out bytes.Buffer
	code := run(context.Background(), args, env, &out)
	return code, out.String()
}

func voidArgs(requestID string) []string {
	return []string{"-request-id", requestID, "-reason", "duplicate request", "-operator", "op-1", "-approver", "op-2"}
}

func TestVoidVoidsACommittedRequest(t *testing.T) {
	j := useSeams(t)
	requestID, svc := record(t, "void-ok")

	code, out := runVoid(t, testEnv(nil), voidArgs(requestID)...)

	assert.Equal(t, exitOK, code, out)
	assert.Contains(t, out, "voided by op-1 (approved by op-2)")
	got, err := svc.Store.Get(context.Background(), requestID)
	require.NoError(t, err)
	assert.Equal(t, domain.ErasureVoided, got.State)
	assert.Equal(t, "op-1", got.VoidedBy)
	assert.Equal(t, "op-2", got.VoidApprovedBy)
	assert.Len(t, j.objects, 1, "a signed void entry is in the journal")

	code, out = runVoid(t, testEnv(nil), voidArgs(requestID)...)
	assert.Equal(t, exitFailed, code)
	assert.Contains(t, out, "already voided")
}

func TestVoidIsRefusedOnceTheDeleteCommitted(t *testing.T) {
	useSeams(t)
	requestID, svc := record(t, "void-late")
	require.NoError(t, svc.Service.Process(context.Background(), requestID))

	code, out := runVoid(t, testEnv(nil), voidArgs(requestID)...)

	assert.Equal(t, exitFailed, code)
	assert.Contains(t, out, "already committed")
}

func TestVoidReportsOtherFailures(t *testing.T) {
	useSeams(t)
	code, out := runVoid(t, testEnv(nil), voidArgs("no-such-request")...)
	assert.Equal(t, exitFailed, code)
	assert.Contains(t, out, "erasure-void:")

	requestID, _ := record(t, "void-same")
	code, out = runVoid(t, testEnv(nil), "-request-id", requestID, "-reason", "r", "-operator", "same", "-approver", "same")
	assert.Equal(t, exitFailed, code)
	assert.Contains(t, out, "approver")
}

func TestVoidUsageErrors(t *testing.T) {
	code, _ := runVoid(t, testEnv(nil), "-bogus")
	assert.Equal(t, exitUsage, code)
	for _, missing := range []string{"request-id", "reason", "operator", "approver"} {
		args := map[string]string{"request-id": "r", "reason": "x", "operator": "o", "approver": "a"}
		args[missing] = " "
		var list []string
		for k, v := range args {
			list = append(list, "-"+k, v)
		}
		code, out := runVoid(t, testEnv(nil), list...)
		assert.Equal(t, exitUsage, code)
		assert.Contains(t, out, "-"+missing+" is required")
	}
}

func TestVoidFailsClosedOnConfiguration(t *testing.T) {
	useSeams(t)
	args := voidArgs("r")

	code, out := runVoid(t, testEnv(map[string]string{"APP_ENV": "production", kit.EnvRefKey: "", kit.EnvLedgerKey: ""}), args...)
	assert.Equal(t, exitFailed, code)
	assert.Contains(t, out, "erasure-void:")

	code, _ = runVoid(t, testEnv(map[string]string{"ERASURE_JOURNAL_BUCKET": ""}), args...)
	assert.Equal(t, exitFailed, code, "no journal configuration")

	code, out = runVoid(t, testEnv(map[string]string{"POSTGRES_URL": ""}), args...)
	assert.Equal(t, exitFailed, code)
	assert.Contains(t, out, "POSTGRES_URL is required")

	openJournal = func(s3journal.Config) (kit.ObjectAppender, error) { return nil, errors.New("no bucket") }
	code, out = runVoid(t, testEnv(nil), args...)
	assert.Equal(t, exitFailed, code)
	assert.Contains(t, out, "no bucket")

	useSeams(t)
	openDB = func(string) (*gorm.DB, error) { return nil, errors.New("db down") }
	code, out = runVoid(t, testEnv(nil), args...)
	assert.Equal(t, exitFailed, code)
	assert.Contains(t, out, "connect to the database: db down")
}

func TestMainExitsWithTheRunCode(t *testing.T) {
	oldExit, oldArgs := exitFn, os.Args
	t.Cleanup(func() { exitFn, os.Args = oldExit, oldArgs })
	got := -1
	exitFn = func(code int) { got = code }
	os.Args = []string{"erasure-void", "-bogus"}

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
	assert.NoError(t, err, "the client makes no request until it is used")
}
