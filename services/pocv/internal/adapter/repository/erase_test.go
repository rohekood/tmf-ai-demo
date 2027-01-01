package repository

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/source/file" // the round-trip test reads the files
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/core/domain"
	pgmigrations "tmf/services/pocv/internal/infrastructure/postgres"
)

const eraseRetention = 7 * 24 * time.Hour

var errInjected = errors.New("injected failure")

// One Postgres container serves the erase tests, each test on a database of its own.
var (
	sharedOnce sync.Once
	sharedPG   *tcpostgres.PostgresContainer
	sharedURL  string // the admin URL, database "postgres"
	sharedErr  error
	freshSeq   int
	freshMu    sync.Mutex
)

func TestMain(m *testing.M) {
	code := m.Run()
	if sharedPG != nil {
		_ = sharedPG.Terminate(context.Background())
	}
	os.Exit(code)
}

// freshDatabase creates an empty database on the shared container and returns its URL.
func freshDatabase(t *testing.T) string {
	t.Helper()
	sharedOnce.Do(func() {
		ctx := context.Background()
		sharedPG, sharedErr = tcpostgres.Run(ctx, "postgres:15",
			tcpostgres.WithDatabase("postgres"), tcpostgres.WithUsername("postgres"), tcpostgres.WithPassword("postgres"),
			testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).WithStartupTimeout(60*time.Second)))
		if sharedErr == nil {
			sharedURL, sharedErr = sharedPG.ConnectionString(ctx, "sslmode=disable")
		}
	})
	if sharedErr != nil {
		log.Printf("cannot start postgres: %v", sharedErr)
	}
	require.NoError(t, sharedErr)
	freshMu.Lock()
	freshSeq++
	name := fmt.Sprintf("erase_%d_%d", time.Now().UnixNano(), freshSeq)
	freshMu.Unlock()
	admin := openGormURL(t, sharedURL)
	require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
	return strings.Replace(sharedURL, "/postgres?", "/"+name+"?", 1)
}

func openGormURL(t *testing.T, url string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(gormPostgres.Open(url), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(8)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

// eraseDB is a migrated database and a handle on it.
func eraseDB(t *testing.T) (*gorm.DB, string) {
	t.Helper()
	url := freshDatabase(t)
	require.NoError(t, pgmigrations.Migrate(url))
	return openGormURL(t, url), url
}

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

func newEraser(t *testing.T, db *gorm.DB) *Eraser {
	t.Helper()
	return NewEraser(db, testKeys(t), eraseRetention)
}

func countOf(t *testing.T, db *gorm.DB, query string, args ...any) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Raw(query, args...).Scan(&n).Error)
	return n
}

func textOf(t *testing.T, db *gorm.DB, query string, args ...any) string {
	t.Helper()
	var s string
	require.NoError(t, db.Raw(query, args...).Scan(&s).Error)
	return s
}

// cartFor is the cart snapshot a checkout stores: the customer, the items with a product
// configuration that carries the place, and a free-text note.
func cartFor(customer string) []byte {
	b, _ := json.Marshal(map[string]any{
		"id": uuid.NewString(), "customerId": customer, "status": "Active", "version": 3,
		"totalPriceAmount": 39.66, "totalPriceCurrency": "EUR", "note": "ring twice, Main Street 1 Tallinn",
		"creditReferral": map[string]any{"reasons": []string{"LOW_SCORE"}},
		"items": []map[string]any{{
			"id": "i1", "offeringId": "off-1", "quantity": 2, "unitAmount": 15.99, "currency": "EUR",
			"productConfig": map[string]string{"place": "Main Street 1 Tallinn"},
		}},
	})
	return b
}

const historyWithDetail = `[{"at":"2026-12-01T10:00:00Z","event":"quote-handover-rejected","reason":"CREDIT_DECLINED","detail":{"reasons":["ARREARS"]}}]`

// testSaga is a saga of customer (on the cart snapshot, as the checkout stores it).
func testSaga(customer string, status domain.SagaStatus, user string) *domain.SagaInstance {
	return &domain.SagaInstance{
		ID: uuid.NewString(), CartID: uuid.NewString(), UserID: user, CurrentStep: domain.StepPayment, Status: status,
		Payload: cartFor(customer), History: []byte(historyWithDetail), PaymentMethodToken: "tok_live_123456789",
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
}

func outboxRow(topic string, payload map[string]any, status string, headers map[string]string) domain.OutboxEvent {
	p, _ := json.Marshal(payload)
	e := domain.OutboxEvent{ID: uuid.NewString(), Topic: topic, Payload: p, Status: status, CreatedAt: time.Now().UTC()}
	if headers != nil {
		e.Headers, _ = json.Marshal(headers)
	}
	return e
}

func asActor(actor string) context.Context {
	return context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, actor)
}

// store writes the saga and events as actor, in a transaction of the transaction manager.
func store(t *testing.T, db *gorm.DB, repo *SagaRepository, actor string, s *domain.SagaInstance, events ...domain.OutboxEvent) {
	t.Helper()
	require.NoError(t, NewTransactionManager(db).Run(asActor(actor), func(ctx context.Context) error {
		return repo.Create(ctx, s, events)
	}))
}

func change(t *testing.T, db *gorm.DB, repo *SagaRepository, actor string, s *domain.SagaInstance, events ...domain.OutboxEvent) {
	t.Helper()
	require.NoError(t, NewTransactionManager(db).Run(asActor(actor), func(ctx context.Context) error {
		return repo.Update(ctx, s, events)
	}))
}

func outboxStatus(t *testing.T, db *gorm.DB, id string) (status, payload, headers string) {
	t.Helper()
	var row struct{ Status, Payload, Headers string }
	require.NoError(t, db.Raw(`SELECT status, payload::text AS payload, coalesce(headers::text, '') AS headers FROM outbox_events WHERE id = ?`, id).Scan(&row).Error)
	return row.Status, row.Payload, row.Headers
}

func confirmations(t *testing.T, db *gorm.DB, ref string) []erasure.Confirmation {
	t.Helper()
	var rows []OutboxTable
	require.NoError(t, db.Where("topic = ? AND payload->>'customerRef' = ?", erasure.ConfirmationRoutingKey, ref).Order("created_at, id").Find(&rows).Error)
	var out []erasure.Confirmation
	for _, r := range rows {
		var c erasure.Confirmation
		require.NoError(t, json.Unmarshal(r.Payload, &c))
		out = append(out, c)
	}
	return out
}

type world struct {
	customer                       string
	completed, byColumn, running   *domain.SagaInstance
	other                          *domain.SagaInstance
	authorize, compensation, stale domain.OutboxEvent
	runningCmd, otherCmd           domain.OutboxEvent
	repo                           *SagaRepository
}

// seeded stores, as the customer (every write carries the customer's own id), a completed saga
// whose customer is only on the cart snapshot, a failed one linked by the column, and one still
// running, with the outbox rows each left, and a completed saga of another customer.
func seeded(t *testing.T, db *gorm.DB) world {
	t.Helper()
	w := world{customer: uuid.NewString(), repo: NewSagaRepository(db, WithErasureKeys(testKeys(t)))}
	hdr := map[string]string{rabbitmq.HeaderUser: w.customer, rabbitmq.HeaderUserID: w.customer, rabbitmq.HeaderCorrelationID: "corr-1"}

	w.completed = testSaga(w.customer, domain.SagaStatusInProgress, w.customer)
	w.authorize = outboxRow(rabbitmq.CmdPaymentTransactionAuthorize, map[string]any{"sagaId": w.completed.ID, "customerId": w.customer, "paymentMethodToken": "tok_live_123456789"}, StatusPublished, hdr)
	w.compensation = outboxRow(rabbitmq.CmdPaymentVoid, map[string]any{"sagaId": w.completed.ID, "reason": "SagaTimedOut"}, StatusPending, hdr)
	w.stale = outboxRow(rabbitmq.CmdOrderManagementCreate, map[string]any{"sagaId": w.completed.ID, "customerId": w.customer}, StatusSkippedStale, hdr)
	store(t, db, w.repo, w.customer, w.completed, w.authorize, w.compensation, w.stale)
	w.completed.Status = domain.SagaStatusCompleted
	w.completed.PaymentMethodToken = ""
	change(t, db, w.repo, "system.pocv", w.completed)

	w.byColumn = testSaga("", domain.SagaStatusFailed, w.customer)
	w.byColumn.CustomerID = &w.customer
	w.byColumn.Payload = []byte(`{"id":"c","note":"x"}`)
	store(t, db, w.repo, w.customer, w.byColumn)

	w.running = testSaga(w.customer, domain.SagaStatusInProgress, w.customer)
	w.runningCmd = outboxRow(rabbitmq.CmdPaymentTransactionAuthorize, map[string]any{"sagaId": w.running.ID, "customerId": w.customer}, StatusPending, hdr)
	store(t, db, w.repo, w.customer, w.running, w.runningCmd)

	other := "other-" + uuid.NewString()
	w.other = testSaga(other, domain.SagaStatusCompleted, other)
	w.otherCmd = outboxRow(rabbitmq.CmdPaymentTransactionAuthorize, map[string]any{"sagaId": w.other.ID, "customerId": other}, StatusPending, map[string]string{rabbitmq.HeaderUser: other})
	store(t, db, w.repo, other, w.other, w.otherCmd)
	return w
}

func sagaRow(t *testing.T, db *gorm.DB, id string) SagaTable {
	t.Helper()
	var s SagaTable
	require.NoError(t, db.First(&s, "id = ?", id).Error)
	return s
}

func TestEraseCustomer_AnonymisesFinishedSagasClearsRunningTokensScrubsOutboxRedactsAuditAndConfirms(t *testing.T) {
	db, _ := eraseDB(t)
	w := seeded(t, db)
	otherBefore := sagaRow(t, db, w.other.ID)

	require.NoError(t, newEraser(t, db).EraseCustomer(asActor(w.customer), strings.ToUpper(w.customer)), "an upper case uuid is canonicalised")

	// The finished sagas keep their row, cart link, status and prices; the person is gone.
	a, b := sagaRow(t, db, w.completed.ID), sagaRow(t, db, w.byColumn.ID)
	require.NotNil(t, a.CustomerID)
	assert.True(t, erasure.IsTombstoneID(*a.CustomerID), *a.CustomerID)
	assert.Equal(t, *a.CustomerID, *b.CustomerID, "one tombstone id per run")
	assert.Equal(t, "COMPLETED", a.Status)
	assert.Equal(t, w.completed.CartID, a.CartID)
	assert.Empty(t, a.UserID)
	assert.Nil(t, a.PaymentMethodToken)
	assert.JSONEq(t, fmt.Sprintf(`{"customerId":%q,"status":"Active","version":3,"totalPriceAmount":39.66,"totalPriceCurrency":"EUR","id":%s,"items":[{"id":"i1","offeringId":"off-1","quantity":2,"unitAmount":15.99,"currency":"EUR"}]}`,
		*a.CustomerID, string(mustField(t, w.completed.Payload, "id"))), string(a.Payload))
	assert.NotContains(t, string(a.Payload), "Main Street")
	assert.JSONEq(t, `[{"at":"2026-12-01T10:00:00Z","event":"quote-handover-rejected","reason":"CREDIT_DECLINED"}]`, string(a.History))

	// A running saga is left to finish; only its payment token is cleared.
	r := sagaRow(t, db, w.running.ID)
	assert.Equal(t, w.customer, r.UserID)
	assert.Contains(t, string(r.Payload), "Main Street")
	assert.Nil(t, r.PaymentMethodToken)
	status, payload, headers := outboxStatus(t, db, w.runningCmd.ID)
	assert.Equal(t, "PENDING", status, "the command of a running saga is still relayed")
	assert.Contains(t, payload, w.customer)
	assert.Contains(t, headers, w.customer)

	// Another customer's saga is untouched.
	assert.Equal(t, otherBefore.Payload, sagaRow(t, db, w.other.ID).Payload)
	assert.Equal(t, otherBefore.UserID, sagaRow(t, db, w.other.ID).UserID)

	// Outbox: what names the customer is redacted (a skipped row too), a compensation command is
	// relayed still but for nobody; another customer's row is untouched.
	_, payload, headers = outboxStatus(t, db, w.authorize.ID)
	assert.JSONEq(t, `{"redacted": true}`, payload)
	assert.NotContains(t, headers, w.customer)
	assert.Contains(t, headers, "corr-1", "the correlation id stays")
	_, payload, _ = outboxStatus(t, db, w.stale.ID)
	assert.JSONEq(t, `{"redacted": true}`, payload)
	status, payload, headers = outboxStatus(t, db, w.compensation.ID)
	assert.Equal(t, "PENDING", status)
	assert.Contains(t, payload, "SagaTimedOut")
	assert.NotContains(t, headers, w.customer)
	status, payload, headers = outboxStatus(t, db, w.otherCmd.ID)
	assert.Equal(t, "PENDING", status)
	assert.Contains(t, payload, "other-")
	assert.Contains(t, headers, "other-")

	// Audit: no copy of the customer's sagas holds the customer or the place, and nobody is named as
	// the customer.
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'saga_instances'
		AND coalesce(new_data, original_data)->>'id' IN (?, ?) AND (original_data::text LIKE ? OR new_data::text LIKE ? OR original_data::text LIKE '%Main Street%' OR new_data::text LIKE '%Main Street%' OR query IS NOT NULL)`,
		w.completed.ID, w.byColumn.ID, "%"+w.customer+"%", "%"+w.customer+"%"))
	assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'saga_instances' AND new_data->>'redacted' = 'true'`))
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, w.customer), "the customer's own writes name the tombstone")
	assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, *a.CustomerID))

	// Tombstone and confirmation carry the HMAC, never the id.
	ref := testKeys(t).CustomerRef(w.customer)
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, ref))
	got := confirmations(t, db, ref)
	require.Len(t, got, 1)
	assert.Equal(t, "pocv", got[0].Service)
	assert.Equal(t, erasure.OutcomeErased, got[0].Outcome)
	assert.EqualValues(t, 2, got[0].Counts["saga_instances"])
	assert.EqualValues(t, 1, got[0].Counts["saga_instances_pending"])
	assert.EqualValues(t, 1, got[0].Counts["saga_payment_method_tokens"])
	assert.Positive(t, got[0].Counts["audit.logged_actions"])
	assert.Positive(t, got[0].Counts["outbox_events"])
	row, _, rowHeaders := func() (string, string, string) {
		var r struct{ Payload, Headers, Status string }
		require.NoError(t, db.Raw(`SELECT payload::text AS payload, coalesce(headers::text, '') AS headers, status FROM outbox_events WHERE topic = ? AND payload->>'customerRef' = ?`, erasure.ConfirmationRoutingKey, ref).Scan(&r).Error)
		assert.NotContains(t, r.Payload, w.customer)
		return r.Status, r.Payload, r.Headers
	}()
	assert.Equal(t, "PENDING", row)
	assert.Empty(t, rowHeaders, "the confirmation names no user")
}

func mustField(t *testing.T, doc []byte, key string) json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(doc, &m))
	return m[key]
}

func TestEraseCustomer_ASecondDeliveryChangesNothingAndConfirmsAgain(t *testing.T) {
	db, _ := eraseDB(t)
	w := seeded(t, db)
	eraser := newEraser(t, db)
	require.NoError(t, eraser.EraseCustomer(context.Background(), w.customer))
	first := *sagaRow(t, db, w.completed.ID).CustomerID

	require.NoError(t, eraser.EraseCustomer(context.Background(), w.customer))

	assert.Equal(t, first, *sagaRow(t, db, w.completed.ID).CustomerID, "no second tombstone id")
	got := confirmations(t, db, testKeys(t).CustomerRef(w.customer))
	require.Len(t, got, 2)
	assert.Equal(t, erasure.OutcomeErased, got[0].Outcome)
	assert.Equal(t, erasure.OutcomeNothingFound, got[1].Outcome)
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys(t).CustomerRef(w.customer)))
}

func TestEraseCustomer_AnUnknownCustomerIsNothingFoundAndStillWritesTheTombstone(t *testing.T) {
	db, _ := eraseDB(t)
	customer := "never-ordered-" + uuid.NewString()

	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))

	got := confirmations(t, db, testKeys(t).CustomerRef(customer))
	require.Len(t, got, 1)
	assert.Equal(t, erasure.OutcomeNothingFound, got[0].Outcome)
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys(t).CustomerRef(customer)))
}

func TestEraseCustomer_ABlankIdIsRefusedAndChangesNothing(t *testing.T) {
	db, _ := eraseDB(t)
	require.Error(t, newEraser(t, db).EraseCustomer(context.Background(), "  "))
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM erased_customers`))
}

// failWhen registers a callback on db that fails the statements of kind that touch needle.
func failWhen(t *testing.T, db *gorm.DB, kind, needle string) {
	t.Helper()
	fn := func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), needle) || tx.Statement.Table == needle {
			_ = tx.AddError(errInjected)
		}
	}
	var err error
	switch kind {
	case "create":
		err = db.Callback().Create().Before("gorm:create").Register("fail:create:"+needle, fn)
	case "query":
		err = db.Callback().Query().Before("gorm:query").Register("fail:query:"+needle, fn)
	case "update":
		err = db.Callback().Update().Before("gorm:update").Register("fail:update:"+needle, fn)
	case "update2": // the second update of the table: the first one is the token clear
		calls := 0
		err = db.Callback().Update().Before("gorm:update").Register("fail:update2:"+needle, func(tx *gorm.DB) {
			if tx.Statement.Table == needle {
				if calls++; calls == 2 {
					_ = tx.AddError(errInjected)
				}
			}
		})
	case "row":
		err = db.Callback().Row().Before("gorm:row").Register("fail:row:"+needle, fn)
	case "raw":
		err = db.Callback().Raw().Before("gorm:raw").Register("fail:raw:"+needle, fn)
	default:
		t.Fatalf("unknown kind %q", kind)
	}
	require.NoError(t, err)
}

func TestEraseCustomer_FailureLeavesTheCustomerWhole(t *testing.T) {
	for _, tc := range []struct{ name, kind, needle string }{
		{"user setting", "raw", "set_config"},
		{"customer lock", "raw", "pg_advisory_xact_lock"},
		{"saga lookup", "query", "saga_instances"},
		{"outbox scrub", "raw", "redacted"},
		{"stale scrub", "raw", "SKIPPED_STALE"},
		{"user strip", "raw", "jsonb_exists(headers"},
		{"token clear", "update", "saga_instances"},
		{"anonymise", "update2", "saga_instances"},
		{"audit redaction", "row", "audit.redact_subject"},
		{"tombstone", "raw", "INSERT INTO erased_customers"},
		{"confirmation", "create", "outbox_events"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, url := eraseDB(t)
			w := seeded(t, db)
			failing := openGormURL(t, url)
			failWhen(t, failing, tc.kind, tc.needle)

			err := newEraser(t, failing).EraseCustomer(context.Background(), w.customer)

			require.ErrorIs(t, err, errInjected)
			assert.NotContains(t, err.Error(), w.customer, "the error reaches the DLQ and the logs")
			assert.Equal(t, w.customer, sagaRow(t, db, w.byColumn.ID).UserID, "rolled back")
			assert.NotNil(t, sagaRow(t, db, w.byColumn.ID).CustomerID)
			assert.False(t, erasure.IsTombstoneID(*sagaRow(t, db, w.byColumn.ID).CustomerID))
			assert.Empty(t, confirmations(t, db, testKeys(t).CustomerRef(w.customer)))
			assert.Zero(t, countOf(t, db, `SELECT count(*) FROM erased_customers`))
		})
	}
}

// gorm logs a failed statement with its arguments interpolated, which would write the customer's id
// into the log of a failed erase: the eraser's handle logs nothing. The control proves the logger of
// the handle the test passes in does log such a failure.
func TestEraseCustomer_AFailedEraseLogsNoCustomerId(t *testing.T) {
	db, url := eraseDB(t)
	customer := uuid.NewString()
	// A real failure: the column the erase reads is gone, so the statement fails in the database.
	require.NoError(t, db.Exec(`ALTER TABLE saga_instances RENAME COLUMN payload TO payload_gone`).Error)
	var logged bytes.Buffer
	failing := openGormURL(t, url)
	failing.Logger = logger.New(log.New(&logged, "", 0), logger.Config{LogLevel: logger.Error})

	require.Error(t, newEraser(t, failing).EraseCustomer(context.Background(), customer))
	assert.Empty(t, logged.String(), "the eraser's handle logs nothing")

	control := failing.Session(&gorm.Session{Logger: failing.Logger})
	var rows []SagaTable
	require.Error(t, control.Where("payload->>'customerId' = ?", customer).Find(&rows).Error)
	assert.Contains(t, logged.String(), customer, "the control handle does log the id")
}

func TestCreate_ForAnErasedCustomerStoresNothing(t *testing.T) {
	db, _ := eraseDB(t)
	customer := uuid.NewString()
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))
	repo := NewSagaRepository(db, WithErasureKeys(testKeys(t)))
	s := testSaga(customer, domain.SagaStatusInProgress, customer)

	store(t, db, repo, customer, s, outboxRow(rabbitmq.CmdInventoryResourceReserve, map[string]any{"sagaId": s.ID}, StatusPending, nil))

	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM saga_instances`))
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM outbox_events WHERE topic = ?`, rabbitmq.CmdInventoryResourceReserve))
	// By the column too.
	c := NewSagaRepository(db, WithErasureKeys(testKeys(t)))
	byColumn := testSaga("", domain.SagaStatusInProgress, "")
	byColumn.CustomerID = &customer
	store(t, db, c, customer, byColumn)
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM saga_instances`))
}

func TestCreate_OfAnotherCustomerOrWithoutACustomerOrWithoutKeysChecksNoLedger(t *testing.T) {
	db, _ := eraseDB(t)
	erased := uuid.NewString()
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), erased))
	repo := NewSagaRepository(db, WithErasureKeys(testKeys(t)))

	store(t, db, repo, "x", testSaga(uuid.NewString(), domain.SagaStatusInProgress, ""))
	store(t, db, repo, "x", testSaga("", domain.SagaStatusInProgress, ""))
	tomb := erasure.NewTombstoneID()
	anonymised := testSaga("", domain.SagaStatusCompleted, "")
	anonymised.CustomerID = &tomb
	store(t, db, repo, "x", anonymised)
	store(t, db, NewSagaRepository(db), "x", testSaga(erased, domain.SagaStatusInProgress, ""))

	assert.EqualValues(t, 4, countOf(t, db, `SELECT count(*) FROM saga_instances`), "nothing is checked without keys or a customer")
}

func TestLedgerFailuresAreReportedAndStoreNothing(t *testing.T) {
	customer := uuid.NewString()
	for _, tc := range []struct{ name, kind, needle string }{
		{"lock", "raw", "pg_advisory_xact_lock"},
		{"ledger", "row", "erased_customers"},
	} {
		t.Run("create "+tc.name, func(t *testing.T) {
			db, url := eraseDB(t)
			failing := openGormURL(t, url)
			failWhen(t, failing, tc.kind, tc.needle)
			repo := NewSagaRepository(failing, WithErasureKeys(testKeys(t)))
			err := NewTransactionManager(failing).Run(context.Background(), func(ctx context.Context) error {
				return repo.Create(ctx, testSaga(customer, domain.SagaStatusInProgress, ""), nil)
			})
			require.ErrorIs(t, err, errInjected)
			assert.Zero(t, countOf(t, db, `SELECT count(*) FROM saga_instances`))
		})
	}
	t.Run("update ledger", func(t *testing.T) {
		db, url := eraseDB(t)
		failing := openGormURL(t, url)
		failWhen(t, failing, "row", "erased_customers")
		repo := NewSagaRepository(failing, WithErasureKeys(testKeys(t)))
		s := testSaga(customer, domain.SagaStatusCompleted, "")
		err := NewTransactionManager(failing).Run(context.Background(), func(ctx context.Context) error {
			return repo.Update(ctx, s, nil)
		})
		require.ErrorIs(t, err, errInjected)
		assert.Zero(t, countOf(t, db, `SELECT count(*) FROM saga_instances`))
	})
}

// A saga that was running when its customer was erased ends later: it is anonymised as it is saved,
// its outbox rows that name the customer are scrubbed, the compensation command it queues is still
// relayed (for nobody), and the audit copies of the saga are redacted.
func TestUpdate_ASagaThatEndsAfterTheEraseIsAnonymisedAsItIsSaved(t *testing.T) {
	db, _ := eraseDB(t)
	w := seeded(t, db)
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), w.customer))
	hdr := map[string]string{rabbitmq.HeaderUser: w.customer, rabbitmq.HeaderUserID: w.customer}

	s := w.running
	s.Status = domain.SagaStatusTimedOut
	s.History = []byte(historyWithDetail)
	void := outboxRow(rabbitmq.CmdPaymentVoid, map[string]any{"sagaId": s.ID, "reason": "SagaTimedOut"}, StatusPending, hdr)
	status := outboxRow(rabbitmq.EvtOrderSagaStatusChanged, map[string]any{"sagaId": s.ID, "status": "TIMED_OUT"}, StatusPending, hdr)
	change(t, db, w.repo, w.customer, s, void, status)

	got := sagaRow(t, db, s.ID)
	require.NotNil(t, got.CustomerID)
	assert.True(t, erasure.IsTombstoneID(*got.CustomerID))
	assert.Empty(t, got.UserID)
	assert.NotContains(t, string(got.Payload), "Main Street")
	assert.JSONEq(t, `[{"at":"2026-12-01T10:00:00Z","event":"quote-handover-rejected","reason":"CREDIT_DECLINED"}]`, string(got.History))
	st, payload, _ := outboxStatus(t, db, w.runningCmd.ID)
	assert.Equal(t, "DEAD", st, "the command that named the customer is never relayed")
	assert.JSONEq(t, `{"redacted": true}`, payload)
	for _, id := range []string{void.ID, status.ID} {
		st, payload, headers := outboxStatus(t, db, id)
		assert.Equal(t, "PENDING", st)
		assert.Contains(t, payload, "sagaId")
		assert.NotContains(t, headers, w.customer)
	}
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'saga_instances'
		AND coalesce(new_data, original_data)->>'id' = ? AND (original_data::text LIKE ? OR new_data::text LIKE ? OR new_data::text LIKE '%Main Street%')`,
		s.ID, "%"+w.customer+"%", "%"+w.customer+"%"))

	// A later change of the anonymised saga (a late reply) keeps it anonymised.
	again := sagaDomain(t, db, s.ID)
	change(t, db, w.repo, "system.pocv", again)
	assert.Equal(t, *got.CustomerID, *sagaRow(t, db, s.ID).CustomerID)
}

func sagaDomain(t *testing.T, db *gorm.DB, id string) *domain.SagaInstance {
	t.Helper()
	s, err := NewSagaRepository(db).Get(context.Background(), id)
	require.NoError(t, err)
	return s
}

func TestUpdate_StaysUntouchedWhileRunningOrWhenTheCustomerWasNotErased(t *testing.T) {
	db, _ := eraseDB(t)
	w := seeded(t, db)
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), w.customer))

	w.running.UserID = w.customer
	change(t, db, w.repo, w.customer, w.running) // still IN_PROGRESS
	assert.Equal(t, w.customer, sagaRow(t, db, w.running.ID).UserID)

	o := sagaDomain(t, db, w.other.ID)
	o.Status = domain.SagaStatusFailed
	change(t, db, w.repo, "x", o)
	assert.Contains(t, string(sagaRow(t, db, w.other.ID).Payload), "other-")
}

func TestUpdate_LateEraseFailuresAreReported(t *testing.T) {
	for _, tc := range []struct{ name, kind, needle string }{
		{"outbox scrub", "raw", "jsonb_exists(payload"},
		{"user strip", "raw", "jsonb_exists(headers"},
		{"audit redaction", "raw", "audit.redact_subject"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, url := eraseDB(t)
			w := seeded(t, db)
			require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), w.customer))
			failing := openGormURL(t, url)
			failWhen(t, failing, tc.kind, tc.needle)
			repo := NewSagaRepository(failing, WithErasureKeys(testKeys(t)))
			s := w.running
			s.Status = domain.SagaStatusFailed
			err := NewTransactionManager(failing).Run(context.Background(), func(ctx context.Context) error { return repo.Update(ctx, s, nil) })
			require.ErrorIs(t, err, errInjected)
			assert.Equal(t, "IN_PROGRESS", sagaRow(t, db, s.ID).Status, "rolled back")
		})
	}
}

func TestUpdate_AFailedEventInsertIsReported(t *testing.T) {
	db, url := eraseDB(t)
	failing := openGormURL(t, url)
	failWhen(t, failing, "create", "outbox_events")
	repo := NewSagaRepository(failing)
	s := testSaga(uuid.NewString(), domain.SagaStatusInProgress, "")
	store(t, db, NewSagaRepository(db), "x", s)
	err := NewTransactionManager(failing).Run(context.Background(), func(ctx context.Context) error {
		return repo.Update(ctx, s, []domain.OutboxEvent{outboxRow("t", map[string]any{}, StatusPending, nil)})
	})
	require.ErrorIs(t, err, errInjected)
}

// The erase locks the customer's sagas: a reply that is committing as the erase runs finishes first,
// and the erase then anonymises the saga it ended.
func TestEraseCustomer_WaitsForAReplyThatIsCommitting(t *testing.T) {
	db, _ := eraseDB(t)
	w := seeded(t, db)
	repo := NewSagaRepository(db, WithErasureKeys(testKeys(t)))
	tm := NewTransactionManager(db)
	locked, release := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		assert.NoError(t, tm.Run(context.Background(), func(ctx context.Context) error {
			s, err := repo.GetForUpdate(ctx, w.running.ID)
			assert.NoError(t, err)
			close(locked)
			<-release
			s.Status = domain.SagaStatusFailed
			return repo.Update(ctx, s, nil)
		}))
	}()
	<-locked
	erased := make(chan error, 1)
	go func() { erased <- newEraser(t, db).EraseCustomer(context.Background(), w.customer) }()
	select {
	case err := <-erased:
		t.Fatalf("the erase did not wait for the saga's lock: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	close(release)
	wg.Wait()
	require.NoError(t, <-erased)

	got := sagaRow(t, db, w.running.ID)
	assert.Equal(t, "FAILED", got.Status)
	require.NotNil(t, got.CustomerID)
	assert.True(t, erasure.IsTombstoneID(*got.CustomerID), "the saga that ended first is anonymised by the erase")
	assert.Empty(t, got.UserID)
}

func TestTerminalSQL_IsTheTerminalStatuses(t *testing.T) {
	for _, s := range []domain.SagaStatus{domain.SagaStatusPending, domain.SagaStatusInProgress, domain.SagaStatusCompleted,
		domain.SagaStatusFailed, domain.SagaStatusCompensating, domain.SagaStatusHeld, domain.SagaStatusTimedOut} {
		assert.Equal(t, s.IsTerminal(), strings.Contains(terminalSQL, "'"+string(s)+"'"), string(s))
	}
	assert.Equal(t, StatusDead, erasure.TerminalOutboxStatus)
}

// The erasure migrations are the kit's templates, rendered once and committed: a template change in
// pkg/erasure that is not regenerated here would leave this service on the old SQL.
func TestErasureMigrations_AreTheKitsTemplatesRendered(t *testing.T) {
	dir := "../../infrastructure/postgres/migrations/"
	read := func(name string) string {
		b, err := os.ReadFile(dir + name)
		require.NoError(t, err)
		return string(b)
	}
	up, down := erasure.LedgerMigration()
	assert.Equal(t, up, read("000016_erased_customers.up.sql"))
	assert.Equal(t, down, read("000016_erased_customers.down.sql"))

	// What a redacted saga row keeps: ids, the step and status, the timestamps. The customer is found
	// by its column and by the saga id (the customer is only on the cart snapshot of most sagas).
	auditUp, auditDown, err := erasure.AuditRedactMigration(erasure.AuditRedactConfig{
		AppRole: "current_user", PseudonymiseActor: true,
		Tables: []erasure.AuditTable{{Name: "saga_instances", IDKeys: []string{"customer_id", "id"}, Keep: []string{
			"id", "cart_id", "order_id", "current_step", "status", "compensation_attempts", "created_at", "updated_at"}}},
	})
	require.NoError(t, err)
	assert.Equal(t, auditUp, read("000017_audit_redact.up.sql"))
	assert.Equal(t, auditDown, read("000017_audit_redact.down.sql"))
}

func TestMigrations000015To000017_DownThenUpRoundTrip(t *testing.T) {
	url := freshDatabase(t)
	m, err := migrate.New("file://../../infrastructure/postgres/migrations", url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	db := openGormURL(t, url)
	customerType := func() string {
		return textOf(t, db, `SELECT data_type FROM information_schema.columns WHERE table_name = 'saga_instances' AND column_name = 'customer_id'`)
	}
	ledger := func() int64 {
		return countOf(t, db, `SELECT count(*) FROM information_schema.tables WHERE table_name = 'erased_customers'`)
	}

	require.NoError(t, m.Up())
	assert.Equal(t, "text", customerType())
	assert.EqualValues(t, 1, ledger())
	tomb := erasure.NewTombstoneID()
	real := uuid.NewString()
	for _, c := range []string{tomb, real} {
		require.NoError(t, db.Exec(`INSERT INTO saga_instances (id, cart_id, customer_id, current_step, status, user_id) VALUES (gen_random_uuid(), gen_random_uuid(), ?, 'INIT', 'FAILED', '')`, c).Error)
	}

	require.NoError(t, m.Steps(-3), "000017, 000016 and 000015 down")
	assert.Equal(t, "uuid", customerType())
	assert.Zero(t, ledger())
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM saga_instances WHERE customer_id = ?`, real), "a real link survives")
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM saga_instances WHERE customer_id IS NULL`), "a tombstone link is cleared")

	require.NoError(t, m.Steps(3), "all three up again")
	assert.Equal(t, "text", customerType())
	assert.EqualValues(t, 1, ledger())
}

// A confirmation the kit refuses (here: no time) fails the erase, and nothing of it is kept.
func TestEraseCustomer_AnInvalidConfirmationFailsTheEraseAndRollsBack(t *testing.T) {
	db, _ := eraseDB(t)
	w := seeded(t, db)
	eraser := newEraser(t, db)
	eraser.now = func() time.Time { return time.Time{} }

	require.Error(t, eraser.EraseCustomer(context.Background(), w.customer))

	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM erased_customers`))
	assert.Equal(t, w.customer, sagaRow(t, db, w.byColumn.ID).UserID)
}
