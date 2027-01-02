package repository_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/pricing/internal/adapter/repository"
	"tmf/services/pricing/internal/core/domain"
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

func newEraser(t *testing.T, db *gorm.DB) *repository.Eraser {
	t.Helper()
	return repository.NewEraser(db, testKeys(t))
}

// newRepo is the repository with the ledger check on, as the service runs with the erasure enabled.
func newRepo(t *testing.T, db *gorm.DB) interface {
	UpsertCustomerTier(context.Context, string, string, string, time.Time) error
	GetCustomerTier(context.Context, string) (string, bool, error)
	GetCustomerCountry(context.Context, string) (string, error)
	SavePendingCart(context.Context, domain.CartSession) error
	PendingCartsOfCustomer(context.Context, string) ([]domain.CartSession, error)
	SaveEvents(context.Context, []domain.OutboxEvent) error
	UpsertCampaign(context.Context, domain.Campaign) error
} {
	t.Helper()
	return repository.NewRepository(db, repository.WithErasureKeys(testKeys(t)))
}

func countOf(t *testing.T, db *gorm.DB, query string, args ...any) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Raw(query, args...).Scan(&n).Error)
	return n
}

// asCustomer is the context of a self-service call: the customer's own id as every identity the
// messaging layer propagates, and the customer's token.
func asCustomer(customer string) context.Context {
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, customer)
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyUser, customer)
	ctx = context.WithValue(ctx, rabbitmq.Key(rabbitmq.HeaderAuthorization), "Bearer "+customer)
	return context.WithValue(ctx, rabbitmq.ContextKeyCorrelationID, "corr-erase")
}

func outboxEvent(topic string) domain.OutboxEvent {
	return domain.OutboxEvent{ID: uuid.NewString(), Topic: topic, Payload: []byte(`{"cartId":"c"}`), Status: domain.OutboxStatusPending, CreatedAt: time.Now()}
}

type seed struct {
	cartA, cartB string
	pending      string // the id of the PENDING outbox row written as the customer
	published    string // the id of a PUBLISHED one
	staff        string // the id of a row written by a staff member
}

// seeded stores, as the customer (every write carries the customer's own id), a tier, two pending
// carts and two outbox rows, and, as a staff member, one outbox row; and a tier and a cart of another
// customer.
func seeded(t *testing.T, db *gorm.DB, customer string) seed {
	t.Helper()
	repo := newRepo(t, db)
	ctx := asCustomer(customer)
	require.NoError(t, repo.UpsertCustomerTier(ctx, customer, "Gold", "", t1))
	s := seed{cartA: uuid.NewString(), cartB: uuid.NewString()}
	for _, id := range []string{s.cartA, s.cartB} {
		require.NoError(t, repo.SavePendingCart(ctx, domain.CartSession{CartID: id, CustomerID: customer, Version: 1,
			Items: []domain.CartItem{{ID: "i", OfferingID: uuid.NewString(), Quantity: 2}}}))
	}
	event := func(ctx context.Context) string {
		e := outboxEvent("cmd.cart.price.update")
		require.NoError(t, repo.SaveEvents(ctx, []domain.OutboxEvent{e}))
		return e.ID
	}
	s.pending, s.published = event(ctx), event(ctx)
	require.NoError(t, db.Exec(`UPDATE outbox_events SET status = 'PUBLISHED' WHERE id = ?`, s.published).Error)
	staff := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "staff-"+uuid.NewString())
	s.staff = event(staff)
	other := uuid.NewString()
	require.NoError(t, repo.UpsertCustomerTier(asCustomer(other), other, "Silver", "", t1))
	require.NoError(t, repo.SavePendingCart(asCustomer(other), domain.CartSession{CartID: uuid.NewString(), CustomerID: other, Version: 1}))
	return s
}

func confirmations(t *testing.T, db *gorm.DB, ref string) []erasure.Confirmation {
	t.Helper()
	var rows []repository.OutboxTable
	require.NoError(t, db.Where("topic = ? AND payload->>'customerRef' = ?", erasure.ConfirmationRoutingKey, ref).Order("created_at, id").Find(&rows).Error)
	var out []erasure.Confirmation
	for _, r := range rows {
		var c erasure.Confirmation
		require.NoError(t, json.Unmarshal(r.Payload, &c))
		out = append(out, c)
	}
	return out
}

func outboxRow(t *testing.T, db *gorm.DB, id string) repository.OutboxTable {
	t.Helper()
	var row repository.OutboxTable
	require.NoError(t, db.First(&row, "id = ?", id).Error)
	return row
}

// auditMark is the newest audit row's time, by the database's clock: what a row written from now on
// is later than.
func auditMark(t *testing.T, db *gorm.DB) time.Time {
	t.Helper()
	var at time.Time
	require.NoError(t, db.Raw(`SELECT coalesce(max(action_tstamp_clk), 'epoch'::timestamptz) FROM audit.logged_actions`).Scan(&at).Error)
	return at
}

func TestEraseCustomer_DeletesTierAndCartsRedactsTheAuditScrubsTheOutboxAndConfirms(t *testing.T) {
	db := setupDB(t)
	customer := uuid.NewString()
	s := seeded(t, db, customer)
	ref := testKeys(t).CustomerRef(customer)
	require.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data->>'id' = ? OR new_data->>'customer_id' = ?`, customer, customer))

	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), strings.ToUpper(customer)), "an id in another form is the same customer")

	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM customer_tiers WHERE id = ?`, customer))
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM pending_carts WHERE customer_id = ?`, customer))
	// Audit: no row names the customer any more, neither as data nor as the actor, and the rows are kept, redacted.
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE original_data::text LIKE ? OR new_data::text LIKE ? OR user_name = ? OR query LIKE ?`,
		"%"+customer+"%", "%"+customer+"%", customer, "%"+customer+"%"))
	assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'customer_tiers' AND new_data->>'redacted' = 'true' AND new_data->>'id' LIKE 'erased-%' AND new_data->>'tier' = 'Gold'`))
	assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'pending_carts' AND original_data->>'redacted' = 'true' AND original_data->>'customer_id' LIKE 'erased-%' AND original_data->>'items' IS NULL`))
	// Outbox: the rows written as the customer lose payload and user, the pending one is DEAD; staff's stays.
	pending := outboxRow(t, db, s.pending)
	assert.Equal(t, domain.OutboxStatusDead, pending.Status)
	assert.JSONEq(t, `{"redacted": true}`, string(pending.Payload))
	assert.Nil(t, pending.Headers)
	published := outboxRow(t, db, s.published)
	assert.Equal(t, domain.OutboxStatusPublished, published.Status)
	assert.JSONEq(t, `{"redacted": true}`, string(published.Payload))
	assert.Nil(t, published.Headers)
	staff := outboxRow(t, db, s.staff)
	assert.Equal(t, domain.OutboxStatusPending, staff.Status)
	assert.JSONEq(t, `{"cartId":"c"}`, string(staff.Payload))
	assert.NotNil(t, staff.Headers)
	// Tombstone and confirmation.
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, ref))
	got := confirmations(t, db, ref)
	require.Len(t, got, 1)
	assert.Equal(t, "pricing", got[0].Service)
	assert.Equal(t, erasure.OutcomeErased, got[0].Outcome)
	assert.EqualValues(t, 1, got[0].Counts["customer_tiers"])
	assert.EqualValues(t, 2, got[0].Counts["pending_carts"])
	assert.Positive(t, got[0].Counts["audit.logged_actions"])
	assert.EqualValues(t, 2, got[0].Counts["outbox_events"])
	assert.EqualValues(t, 2, got[0].Counts["outbox_events.headers"])
	confirmation := outboxRow(t, db, got0ID(t, db, ref))
	assert.NotContains(t, string(confirmation.Payload), customer)
	assert.Equal(t, domain.OutboxStatusPending, confirmation.Status)
	assert.Nil(t, confirmation.Headers, "the confirmation carries no user")
}

func got0ID(t *testing.T, db *gorm.DB, ref string) string {
	t.Helper()
	var id string
	require.NoError(t, db.Raw(`SELECT id FROM outbox_events WHERE topic = ? AND payload->>'customerRef' = ? LIMIT 1`, erasure.ConfirmationRoutingKey, ref).Scan(&id).Error)
	return id
}

func TestEraseCustomer_OtherCustomersAreUntouched(t *testing.T) {
	db := setupDB(t)
	customer := uuid.NewString()
	seeded(t, db, customer)
	var other string
	require.NoError(t, db.Raw(`SELECT id FROM customer_tiers WHERE tier = 'Silver' ORDER BY updated_at DESC LIMIT 1`).Scan(&other).Error)
	require.NotEmpty(t, other)

	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))

	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM customer_tiers WHERE id = ?`, other))
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM pending_carts WHERE customer_id = ?`, other))
	assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data->>'customer_id' = ?`, other))
}

func TestEraseCustomer_ASecondDeliveryChangesNothingAndConfirmsAgain(t *testing.T) {
	db := setupDB(t)
	customer := uuid.NewString()
	seeded(t, db, customer)
	eraser := newEraser(t, db)
	require.NoError(t, eraser.EraseCustomer(context.Background(), customer))
	tombstones := func() int64 {
		return countOf(t, db, `SELECT count(DISTINCT new_data->>'id') FROM audit.logged_actions WHERE table_name = 'customer_tiers' AND new_data->>'id' LIKE 'erased-%'`)
	}
	before := tombstones()

	require.NoError(t, eraser.EraseCustomer(context.Background(), customer))

	assert.Equal(t, before, tombstones(), "no second tombstone id")
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys(t).CustomerRef(customer)))
	got := confirmations(t, db, testKeys(t).CustomerRef(customer))
	require.Len(t, got, 2)
	assert.Equal(t, erasure.OutcomeNothingFound, got[1].Outcome)
}

func TestEraseCustomer_AnUnknownCustomerIsNothingFoundAndStillWritesTheTombstone(t *testing.T) {
	db := setupDB(t)
	customer := uuid.NewString()

	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))

	got := confirmations(t, db, testKeys(t).CustomerRef(customer))
	require.Len(t, got, 1)
	assert.Equal(t, erasure.OutcomeNothingFound, got[0].Outcome)
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys(t).CustomerRef(customer)))
}

// A customer id that is not a uuid cannot be in a uuid column: the erase must not compare it there (the
// statement would fail and be retried for ever), and still tombstones and confirms.
func TestEraseCustomer_AnIdThatIsNotAUuidIsNothingFoundNotAFailure(t *testing.T) {
	db := setupDB(t)
	customer := "cust-" + uuid.NewString()

	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))

	got := confirmations(t, db, testKeys(t).CustomerRef(customer))
	require.Len(t, got, 1)
	assert.Equal(t, erasure.OutcomeNothingFound, got[0].Outcome)
}

func TestEraseCustomer_ABlankIdIsRefusedAndChangesNothing(t *testing.T) {
	db := setupDB(t)

	err := newEraser(t, db).EraseCustomer(context.Background(), " ")

	require.ErrorIs(t, err, erasure.ErrInvalidCustomerID)
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys(t).CustomerRef(" ")))
}

func TestEraseCustomer_FailureLeavesTheCustomerWhole(t *testing.T) {
	for _, tc := range []struct{ name, kind, needle string }{
		{"user setting", "raw", "set_config"},
		{"customer lock", "raw", "pg_advisory_xact_lock"},
		{"tier delete", "delete", "customer_tiers"},
		{"carts delete", "delete", "pending_carts"},
		{"audit redaction", "row", "audit.redact_subject"},
		{"outbox scrub", "raw", "redacted"},
		{"outbox headers", "raw", "SET headers = NULL"},
		{"tombstone", "raw", "INSERT INTO erased_customers"},
		{"confirmation", "create", "outbox_events"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupDB(t)
			customer := uuid.NewString()
			s := seeded(t, db, customer)
			if tc.kind == "row" {
				failRow(t, db, tc.needle)
			} else {
				failWhen(t, db, tc.kind, tc.needle)
			}

			err := newEraser(t, db).EraseCustomer(context.Background(), customer)

			require.ErrorIs(t, err, errInjected)
			assert.NotContains(t, err.Error(), customer, "the error reaches the DLQ and the logs")
			clean := openGorm(t, strings.TrimSpace(dbURL))
			assert.EqualValues(t, 1, countOf(t, clean, `SELECT count(*) FROM customer_tiers WHERE id = ?`, customer), "rolled back")
			assert.EqualValues(t, 2, countOf(t, clean, `SELECT count(*) FROM pending_carts WHERE customer_id = ?`, customer))
			assert.Equal(t, domain.OutboxStatusPending, outboxRow(t, clean, s.pending).Status)
			assert.Empty(t, confirmations(t, clean, testKeys(t).CustomerRef(customer)))
			assert.Zero(t, countOf(t, clean, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys(t).CustomerRef(customer)))
		})
	}
}

func openGorm(t *testing.T, url string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(gormPostgres.Open(url), &gorm.Config{})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

// failRow fails every statement that reads rows back (Raw(...).Scan) and touches needle.
func failRow(t *testing.T, db *gorm.DB, needle string) {
	t.Helper()
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register("fail:row:"+needle, func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), needle) {
			_ = tx.AddError(errInjected)
		}
	}))
}

// gorm logs a failed statement with its arguments interpolated, which would write the customer's id into
// the log of a failed erase: the eraser's handle logs nothing. The control proves the logger of the
// handle the test passes in does log such a failure.
func TestEraseCustomer_AFailedEraseLogsNoCustomerId(t *testing.T) {
	var logged bytes.Buffer
	db, err := gorm.Open(gormPostgres.Open(strings.TrimSpace(dbURL)), &gorm.Config{
		Logger: logger.New(&bufLogger{&logged}, logger.Config{LogLevel: logger.Info}),
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	customer := uuid.NewString()
	_ = db.Exec(`SELECT * FROM no_such_table WHERE id = ?`, customer).Error
	require.Contains(t, logged.String(), customer)
	logged.Reset()
	require.NoError(t, db.Callback().Delete().Before("gorm:delete").Register("fail:log:probe", func(tx *gorm.DB) {
		if tx.Statement.Table == "customer_tiers" {
			_ = tx.AddError(errInjected)
		}
	}))

	err = newEraser(t, db).EraseCustomer(context.Background(), customer)

	require.ErrorIs(t, err, errInjected)
	assert.NotContains(t, logged.String(), customer)
}

type bufLogger struct{ b *bytes.Buffer }

func (l *bufLogger) Printf(format string, args ...any) { _, _ = fmt.Fprintf(l.b, format, args...) }

// The erase is a write of the system whoever is in the context: a self-service deletion carries the
// customer's own id, which must not name the rows the erase writes itself.
func TestEraseCustomer_RunsAsTheSystemWhoeverIsInTheContext(t *testing.T) {
	db := setupDB(t)
	customer := uuid.NewString()
	seeded(t, db, customer)
	started := auditMark(t, db)

	require.NoError(t, newEraser(t, db).EraseCustomer(asCustomer(customer), customer))

	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE action_tstamp_clk > ? AND user_name = ?`, started, customer))
	assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE action_tstamp_clk > ? AND user_name = 'system.pricing' AND action = 'D'`, started))
}

// After the erase nothing a late or redelivered message carries can bring the customer back.
func TestLateWrites_AfterTheEraseStoreNothingOfTheCustomer(t *testing.T) {
	db := setupDB(t)
	customer := uuid.NewString()
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))
	repo := newRepo(t, db)
	ctx := asCustomer(customer)
	started := auditMark(t, db)

	require.NoError(t, repo.UpsertCustomerTier(ctx, customer, "Gold", "", t3), "a late evt.customer.updated is acknowledged")
	require.NoError(t, repo.UpsertCustomerTier(ctx, strings.ToUpper(customer), "Gold", "", t3), "in any form of the id")
	require.NoError(t, repo.SavePendingCart(ctx, domain.CartSession{CartID: uuid.NewString(), CustomerID: customer, Version: 1}))
	e := outboxEvent("cmd.cart.price.update")
	require.NoError(t, repo.SaveEvents(ctx, []domain.OutboxEvent{e}), "the event is stored")

	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM customer_tiers WHERE id = ?`, customer))
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM pending_carts WHERE customer_id = ?`, customer))
	_, found, err := repo.GetCustomerTier(ctx, customer)
	require.NoError(t, err)
	assert.False(t, found)
	row := outboxRow(t, db, e.ID)
	assert.JSONEq(t, `{"X-Correlation-ID":"corr-erase"}`, string(row.Headers), "no user in the headers of the erased customer's write")
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE action_tstamp_clk > ? AND user_name = ?`, started, customer))
}

// The ledger is checked for the customer of the entity and for the acting user, which differ when
// a staff member changes a cart of a customer: neither one erased blocks the other's writes.
func TestLateWrites_ALiveCustomerIsNotBlockedByTheLedger(t *testing.T) {
	db := setupDB(t)
	repo := newRepo(t, db)
	customer := uuid.NewString()
	staff := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "staff-"+uuid.NewString())

	require.NoError(t, repo.UpsertCustomerTier(staff, customer, "Gold", "", t1))
	require.NoError(t, repo.UpsertCustomerTier(context.Background(), customer, "Silver", "", t2))

	tier, found, err := repo.GetCustomerTier(context.Background(), customer)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "Silver", tier)
}

func TestLedgerFailuresAreReportedAndStoreNothing(t *testing.T) {
	for _, needle := range []string{"pg_advisory_xact_lock", "erased_customers"} {
		t.Run(needle, func(t *testing.T) {
			db := setupDB(t)
			if needle == "erased_customers" {
				failRow(t, db, needle)
			} else {
				failWhen(t, db, "raw", needle)
			}
			repo := newRepo(t, db)
			customer := uuid.NewString()
			cart := domain.CartSession{CartID: uuid.NewString(), CustomerID: customer, Version: 1}

			// With the customer as the actor the failure is the actor's check; as the system it is the entity's.
			for _, ctx := range []context.Context{asCustomer(customer), context.Background()} {
				require.ErrorIs(t, repo.UpsertCustomerTier(ctx, customer, "Gold", "", t1), errInjected)
				require.ErrorIs(t, repo.SavePendingCart(ctx, cart), errInjected)
			}
			require.ErrorIs(t, repo.SaveEvents(asCustomer(customer), []domain.OutboxEvent{outboxEvent("x")}), errInjected)
			assert.Zero(t, countOf(t, db, `SELECT count(*) FROM customer_tiers WHERE id = ?`, customer))
			assert.Zero(t, countOf(t, db, `SELECT count(*) FROM pending_carts WHERE cart_id = ?`, cart.CartID))
		})
	}
}

// Without the erasure keys (the erasure consumer is off) no ledger is read: a write works on a database whose
// ledger table is unreadable.
func TestWithoutKeys_NoLedgerIsChecked(t *testing.T) {
	db := setupDB(t)
	failRow(t, db, "erased_customers")
	failWhen(t, db, "raw", "pg_advisory_xact_lock")
	repo := repository.NewRepository(db)
	customer := uuid.NewString()

	require.NoError(t, repo.UpsertCustomerTier(asCustomer(customer), customer, "Gold", "", t1))
	require.NoError(t, repo.SavePendingCart(asCustomer(customer), domain.CartSession{CartID: uuid.NewString(), CustomerID: customer, Version: 1}))
	require.NoError(t, repo.SaveEvents(asCustomer(customer), []domain.OutboxEvent{outboxEvent("x")}))
}

// An erase and writes of the same customer take turns, so the write that commits second sees the other:
// no tier or cart under the real id survives the erase.
func TestEraseCustomer_ConcurrentWritesNeverLeaveARowOfTheCustomer(t *testing.T) {
	db := setupDB(t)
	repo := newRepo(t, db)
	customer := uuid.NewString()
	done := make(chan error, 9)
	for i := range 4 {
		go func() {
			done <- repo.UpsertCustomerTier(asCustomer(customer), customer, "Gold", "", t1.Add(time.Duration(i)*time.Second))
		}()
		go func() {
			done <- repo.SavePendingCart(asCustomer(customer), domain.CartSession{CartID: uuid.NewString(), CustomerID: customer, Version: 1})
		}()
	}
	go func() { done <- newEraser(t, db).EraseCustomer(context.Background(), customer) }()
	for range 9 {
		require.NoError(t, <-done)
	}

	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM customer_tiers WHERE id = ?`, customer))
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM pending_carts WHERE customer_id = ?`, customer))
}

// The audit user_name of the customer's own writes is pseudonymised, a staff name stays, and an actor
// that differs only in case is another user (PERSONAL_DATA.md 4.8).
func TestEraseCustomer_PseudonymisesTheCustomersOwnAuditUserNameAndKeepsStaff(t *testing.T) {
	db := setupDB(t)
	repo := newRepo(t, db)
	customer := uuid.NewString()
	other := uuid.NewString()
	staff := "staff-" + uuid.NewString()
	require.NoError(t, repo.UpsertCustomerTier(asCustomer(customer), customer, "Gold", "", t1))
	// The customer's own id as the actor of a write that names another customer: kept data, actor renamed.
	require.NoError(t, repo.UpsertCustomerTier(asCustomer(customer), other, "Silver", "", t1))
	require.NoError(t, repo.UpsertCustomerTier(context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, staff), other, "Bronze", "", t2))

	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))

	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, customer))
	assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, staff))
	assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name LIKE 'erased-%' AND new_data->>'id' = ?`, other))
}

// The erasure migrations are the kit's templates, rendered once and committed, with the lock timeout
// every migration sets: a template change in pkg/erasure that is not regenerated here would leave this
// service on the old SQL.
func TestErasureMigrations_AreTheKitsTemplatesRendered(t *testing.T) {
	dir := "../../../internal/infrastructure/postgres/migrations/"
	read := func(name string) string {
		b, err := os.ReadFile(dir + name)
		require.NoError(t, err)
		return string(b)
	}
	const lock = "SET LOCAL lock_timeout = '5s';\n\n"
	up, down := erasure.LedgerMigration()
	assert.Equal(t, lock+up, read("000009_erased_customers.up.sql"))
	assert.Equal(t, "-- LOSSY: drops the tombstone ledger, so a late evt.customer.created|updated of an erased customer\n"+
		"-- would recreate its tier; the ledger is rebuilt only by running the erase again.\n"+lock+down, read("000009_erased_customers.down.sql"))

	auditUp, auditDown, err := erasure.AuditRedactMigration(erasure.AuditRedactConfig{
		AppRole: "current_user", PseudonymiseActor: true,
		Tables: []erasure.AuditTable{
			{Name: "customer_tiers", IDKeys: []string{"id"}, Keep: []string{"tier", "updated_at", "source_updated_at"}},
			{Name: "pending_carts", Keep: []string{"cart_id", "version", "updated_at"}},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, lock+auditUp, read("000010_audit_redact.up.sql"))
	assert.Equal(t, lock+auditDown, read("000010_audit_redact.down.sql"))
}

func TestMigrations000009And000010_DownThenUpRoundTrip(t *testing.T) {
	setupDB(t)
	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", testDBURL())
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	require.NoError(t, m.Migrate(11), "past the audit lookup indexes (000012 to 000017), which this round trip does not cover")
	require.NoError(t, m.Steps(-3), "000011, 000010 and 000009 down")
	t.Cleanup(func() { _ = m.Up() })
	db := openGorm(t, testDBURL())
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM pg_proc WHERE proname = 'redact_subject'`))
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM information_schema.tables WHERE table_name = 'erased_customers'`))
	require.NoError(t, m.Steps(3), "000009, 000010 and 000011 up again")
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM information_schema.tables WHERE table_name = 'erased_customers'`))
}

// DEAD is the status the kit's scrub moves a pending row to, and the relay never selects it.
func TestOutboxStatusDead_IsTheKitsTerminalStatus(t *testing.T) {
	assert.Equal(t, erasure.TerminalOutboxStatus, domain.OutboxStatusDead)
	assert.Equal(t, "pricing", repository.ServiceName)
}

// The customer's country (the tax region, derived from the postal address) is personal data: after the
// erase neither the stored country nor any audit image of it is left, and the lookup finds none.
func TestEraseCustomer_RemovesTheStoredCountryAndItsAuditImages(t *testing.T) {
	db := setupDB(t)
	repo := newRepo(t, db)
	customer := uuid.NewString()
	other := uuid.NewString()
	require.NoError(t, repo.UpsertCustomerTier(asCustomer(customer), customer, "Gold", "EE", t1))
	require.NoError(t, repo.UpsertCustomerTier(asCustomer(other), other, "Silver", "FI", t1))
	got, err := repo.GetCustomerCountry(context.Background(), customer)
	require.NoError(t, err)
	require.Equal(t, "EE", got, "the country is stored before the erase")
	require.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'customer_tiers' AND new_data->>'country' = 'EE'`))

	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))

	got, err = repo.GetCustomerCountry(context.Background(), customer)
	require.NoError(t, err)
	assert.Empty(t, got, "no country is answered for the erased customer")
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM customer_tiers WHERE id = ? OR (country = 'EE' AND tier = 'Gold' AND id = ?)`, customer, customer))
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'customer_tiers' AND new_data->>'country' = 'EE' AND new_data->>'tier' = 'Gold'`),
		"the audit images of the row no longer carry the country")
	other2, err := repo.GetCustomerCountry(context.Background(), other)
	require.NoError(t, err)
	assert.Equal(t, "FI", other2, "another customer's country is untouched")
}
