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
	"tmf/services/quote/internal/adapter/repository"
	"tmf/services/quote/internal/core/domain"
)

const retention = 7 * 24 * time.Hour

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
	return repository.NewEraser(db, testKeys(t), retention)
}

// writer is the part of the repository the late-write tests drive.
type writer interface {
	UpsertPricedCart(context.Context, domain.PricedCart) error
	CreateQuote(context.Context, domain.Quote) error
	MarkAccepted(context.Context, string, time.Time, func(domain.Quote) domain.OutboxEvent) error
	MarkClosed(context.Context, string, string, time.Time) error
}

func newRepo(t *testing.T, db *gorm.DB) writer {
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

type seed struct {
	open, accepted, publishedAccepted domain.Quote
	cart                              domain.PricedCart
	other                             domain.Quote
	// events are the ids of the evt.quote.accepted outbox rows, by quote id.
	events map[string]string
}

// seeded stores, as the customer (every write carries the customer's own id), an approved quote, two
// accepted ones (the event of one is already PUBLISHED) and a priced cart, and an accepted quote
// and a priced cart of another customer.
func seeded(t *testing.T, db *gorm.DB, customer string) seed {
	t.Helper()
	repo := newRepo(t, db)
	ctx := asCustomer(customer)
	s := seed{events: map[string]string{}}
	quote := func(c string) domain.Quote {
		q := newQuote(c, t0)
		require.NoError(t, repo.CreateQuote(ctx, q))
		return q
	}
	accept := func(q domain.Quote) domain.Quote {
		require.NoError(t, repo.MarkAccepted(ctx, q.ID, t0, func(aq domain.Quote) domain.OutboxEvent {
			// Created now: a PUBLISHED row older than the pruner's retention is the pruner's, not the erase's.
			evt := domain.AcceptedEvent(uuid.NewString(), aq, time.Now())
			s.events[aq.ID] = evt.ID
			return evt
		}))
		q.State = domain.StateAccepted
		return q
	}
	s.open = quote(customer)
	s.accepted = accept(quote(customer))
	s.publishedAccepted = accept(quote(customer))
	require.NoError(t, db.Exec(`UPDATE outbox_events SET status = 'PUBLISHED' WHERE id = ?`, s.events[s.publishedAccepted.ID]).Error)
	s.cart = newCart("cart-"+uuid.NewString(), 1, 39.66)
	s.cart.CustomerID = customer
	require.NoError(t, repo.UpsertPricedCart(ctx, s.cart))
	other := "other-" + uuid.NewString()
	s.other = accept(quote(other))
	otherCart := newCart("cart-"+uuid.NewString(), 1, 39.66)
	otherCart.CustomerID = other
	require.NoError(t, repo.UpsertPricedCart(ctx, otherCart))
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

// auditMark is the newest audit row's time, by the database's clock: what a row written from now on
// is later than.
func auditMark(t *testing.T, db *gorm.DB) time.Time {
	t.Helper()
	var at time.Time
	require.NoError(t, db.Raw(`SELECT coalesce(max(action_tstamp_clk), 'epoch'::timestamptz) FROM audit.logged_actions`).Scan(&at).Error)
	return at
}

func customerOf(t *testing.T, db *gorm.DB, quoteID string) string {
	t.Helper()
	var c string
	require.NoError(t, db.Raw(`SELECT customer_id FROM quotes WHERE id = ?`, quoteID).Scan(&c).Error)
	return c
}

func TestEraseCustomer_DeletesTheOpenQuotesAnonymisesTheAcceptedOnesRedactsTheAuditScrubsTheOutboxAndConfirms(t *testing.T) {
	db := setupDB(t)
	customer := "cust-" + uuid.NewString()
	s := seeded(t, db, customer)
	otherBefore := customerOf(t, db, s.other.ID)
	started := auditMark(t, db)

	require.NoError(t, newEraser(t, db).EraseCustomer(asCustomer(customer), customer))

	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM quotes WHERE id = ?`, s.open.ID), "an unaccepted quote is deleted")
	a, b := customerOf(t, db, s.accepted.ID), customerOf(t, db, s.publishedAccepted.ID)
	assert.True(t, erasure.IsTombstoneID(a), a)
	assert.Equal(t, a, b, "one tombstone id per run")
	var kept struct {
		CartID string
		State  string
		Items  string
	}
	require.NoError(t, db.Raw(`SELECT cart_id, state, items::text AS items FROM quotes WHERE id = ?`, s.accepted.ID).Scan(&kept).Error)
	assert.Equal(t, s.accepted.CartID, kept.CartID, "the cart link is kept (documented): the cart itself is erased by shopping-cart")
	assert.Equal(t, domain.StateAccepted, kept.State)
	assert.Contains(t, kept.Items, "off-1", "what was sold stays")
	assert.Equal(t, otherBefore, customerOf(t, db, s.other.ID), "another customer's quote is untouched")
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM priced_carts WHERE customer_id = ?`, customer))
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM priced_carts WHERE customer_id = (SELECT customer_id FROM quotes WHERE id = ?)`, s.other.ID))

	// No audit copy of the customer's rows holds the customer, and the trail of who did what stays.
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'quotes'
		AND coalesce(new_data, original_data)->>'id' IN (?, ?, ?)
		AND (original_data::text LIKE ? OR new_data::text LIKE ? OR query IS NOT NULL)`,
		s.open.ID, s.accepted.ID, s.publishedAccepted.ID, "%"+customer+"%", "%"+customer+"%"))
	assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'quotes'
		AND coalesce(new_data, original_data)->>'id' = ? AND coalesce(new_data, original_data)->>'redacted' = 'true'`, s.accepted.ID))
	assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE action = 'D' AND original_data->>'id' = ?`, s.open.ID),
		"the delete is audited, redacted")

	// The erase's own audit rows are the system's, never the customer's.
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE action_tstamp_clk > ? AND user_name = ?`, started, customer))
	assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE action_tstamp_clk > ? AND user_name = 'system.quote'`, started))

	// The outbox rows that name the customer lose their payload; a pending one is never relayed.
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM outbox_events WHERE payload::text LIKE ?`, "%"+customer+"%"))
	var pending, published struct{ Status, Payload string }
	require.NoError(t, db.Raw(`SELECT status, payload::text AS payload FROM outbox_events WHERE id = ?`, s.events[s.accepted.ID]).Scan(&pending).Error)
	assert.Equal(t, "DEAD", pending.Status, "a pending row is never relayed")
	assert.JSONEq(t, `{"redacted": true}`, pending.Payload)
	require.NoError(t, db.Raw(`SELECT status, payload::text AS payload FROM outbox_events WHERE id = ?`, s.events[s.publishedAccepted.ID]).Scan(&published).Error)
	assert.Equal(t, "PUBLISHED", published.Status)
	assert.JSONEq(t, `{"redacted": true}`, published.Payload)
	var otherPayload string
	require.NoError(t, db.Raw(`SELECT payload::text FROM outbox_events WHERE id = ?`, s.events[s.other.ID]).Scan(&otherPayload).Error)
	assert.Contains(t, otherPayload, "other-")

	// The tombstone and the confirmation, which carry the HMAC and never the id.
	ref := testKeys(t).CustomerRef(customer)
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, ref))
	got := confirmations(t, db, ref)
	require.Len(t, got, 1)
	assert.Equal(t, "quote", got[0].Service)
	assert.Equal(t, erasure.OutcomeErased, got[0].Outcome)
	assert.EqualValues(t, 3, got[0].Counts["quotes"])
	assert.EqualValues(t, 1, got[0].Counts["priced_carts"])
	assert.Positive(t, got[0].Counts["audit.logged_actions"])
	assert.EqualValues(t, 2, got[0].Counts["outbox_events"])
	var row struct{ Payload, Status string }
	require.NoError(t, db.Raw(`SELECT payload::text AS payload, status FROM outbox_events WHERE topic = ? AND payload->>'customerRef' = ?`, erasure.ConfirmationRoutingKey, ref).Scan(&row).Error)
	assert.NotContains(t, row.Payload, customer)
	assert.Equal(t, domain.OutboxStatusPending, row.Status, "the relay publishes it")
}

func TestEraseCustomer_ASecondDeliveryChangesNothingAndConfirmsAgain(t *testing.T) {
	db := setupDB(t)
	customer := "cust-" + uuid.NewString()
	s := seeded(t, db, customer)
	eraser := newEraser(t, db)
	require.NoError(t, eraser.EraseCustomer(context.Background(), customer))
	first := customerOf(t, db, s.accepted.ID)

	require.NoError(t, eraser.EraseCustomer(context.Background(), customer))

	assert.Equal(t, first, customerOf(t, db, s.accepted.ID), "no second tombstone id")
	got := confirmations(t, db, testKeys(t).CustomerRef(customer))
	require.Len(t, got, 2)
	assert.Equal(t, erasure.OutcomeErased, got[0].Outcome)
	assert.Equal(t, erasure.OutcomeNothingFound, got[1].Outcome)
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys(t).CustomerRef(customer)))
}

func TestEraseCustomer_AnUnknownCustomerIsNothingFoundAndStillWritesTheTombstone(t *testing.T) {
	db := setupDB(t)
	customer := "never-quoted-" + uuid.NewString()

	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))

	got := confirmations(t, db, testKeys(t).CustomerRef(customer))
	require.Len(t, got, 1)
	assert.Equal(t, erasure.OutcomeNothingFound, got[0].Outcome)
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys(t).CustomerRef(customer)))
}

func TestEraseCustomer_FailureLeavesTheCustomerWhole(t *testing.T) {
	for _, tc := range []struct{ name, kind, needle string }{
		{"user setting", "raw", "set_config"},
		{"customer lock", "raw", "pg_advisory_xact_lock"},
		{"quotes lock", "query", "quotes"},
		{"quotes anonymise", "update", "quotes"},
		{"quotes delete", "delete", "quotes"},
		{"carts delete", "delete", "priced_carts"},
		{"audit redaction", "row", "audit.redact_subject"},
		{"outbox scrub", "raw", "redacted"},
		{"tombstone", "raw", "INSERT INTO erased_customers"},
		{"confirmation", "create", "outbox_events"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupDB(t)
			customer := "cust-" + uuid.NewString()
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
			assert.Equal(t, customer, customerOf(t, clean, s.accepted.ID), "rolled back")
			assert.EqualValues(t, 1, countOf(t, clean, `SELECT count(*) FROM quotes WHERE id = ?`, s.open.ID))
			assert.Empty(t, confirmations(t, clean, testKeys(t).CustomerRef(customer)))
			assert.Zero(t, countOf(t, clean, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys(t).CustomerRef(customer)))
		})
	}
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

// failRowOf fails the row reads of a table (a scanned column: the table is known before the SQL is built).
func failRowOf(t *testing.T, db *gorm.DB, table string) {
	t.Helper()
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register("fail:rowof:"+table, func(tx *gorm.DB) {
		if tx.Statement.Table == table {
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
	customer := "cust-" + uuid.NewString()
	// A statement of the handle itself is logged (the control)...
	_ = db.Exec(`SELECT * FROM no_such_table WHERE id = ?`, customer).Error
	require.Contains(t, logged.String(), customer)
	logged.Reset()
	// ...the eraser's is not, whichever statement fails.
	require.NoError(t, db.Callback().Delete().Before("gorm:delete").Register("fail:log:probe", func(tx *gorm.DB) {
		if tx.Statement.Table == "quotes" {
			_ = tx.AddError(errInjected)
		}
	}))

	err = newEraser(t, db).EraseCustomer(context.Background(), customer)

	require.ErrorIs(t, err, errInjected)
	assert.NotContains(t, logged.String(), customer)
}

type bufLogger struct{ b *bytes.Buffer }

func (l *bufLogger) Printf(format string, args ...any) { _, _ = fmt.Fprintf(l.b, format, args...) }

func TestEraseCustomer_ABlankIdIsRefusedAndChangesNothing(t *testing.T) {
	db := setupDB(t)

	err := newEraser(t, db).EraseCustomer(context.Background(), " ")

	require.ErrorIs(t, err, erasure.ErrInvalidCustomerID)
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys(t).CustomerRef(" ")))
}

// The erase is a write of the system whoever asks for it: a self-service deletion carries the
// customer's own id, which must not name the erase's own rows, so an erase run as the context user
// would leave the id in the rows it writes itself.
func TestEraseCustomer_RunsAsTheSystemWhoeverIsInTheContext(t *testing.T) {
	db := setupDB(t)
	customer := "cust-alice-" + uuid.NewString()
	s := seeded(t, db, customer)
	require.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, customer),
		"the customer's own writes before the erase are attributed to them")

	require.NoError(t, newEraser(t, db).EraseCustomer(asCustomer(customer), customer))

	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, customer),
		"the erase wrote no row as the customer and the customer's own earlier rows are pseudonymised")
	assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = 'system.quote' AND action = 'U' AND new_data->>'id' = ?`, s.accepted.ID),
		"the erase's own update is the system's")
	assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = 'system.quote' AND action = 'D' AND original_data->>'id' = ?`, s.open.ID))
}

// A priced cart that arrives after the erase (a redelivery, a late event) is dropped: it would bring
// the customer's id back.
func TestUpsertPricedCart_AfterTheEraseStoresNothing(t *testing.T) {
	db := setupDB(t)
	customer := "cust-" + uuid.NewString()
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))
	cart := newCart("cart-"+uuid.NewString(), 1, 10)
	cart.CustomerID = customer

	require.NoError(t, newRepo(t, db).UpsertPricedCart(asCustomer(customer), cart))

	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM priced_carts WHERE cart_id = ?`, cart.CartID))
}

func TestUpsertPricedCart_WithoutACustomerOrWithoutKeysChecksNoLedger(t *testing.T) {
	db := setupDB(t)
	repo := newRepo(t, db)
	anonymous := newCart("cart-"+uuid.NewString(), 1, 10)
	anonymous.CustomerID = ""
	require.NoError(t, repo.UpsertPricedCart(context.Background(), anonymous))
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM priced_carts WHERE cart_id = ?`, anonymous.CartID))

	customer := "cust-" + uuid.NewString()
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))
	cart := newCart("cart-"+uuid.NewString(), 1, 10)
	cart.CustomerID = customer
	require.NoError(t, repository.NewRepository(db).UpsertPricedCart(context.Background(), cart))
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM priced_carts WHERE cart_id = ?`, cart.CartID), "no keys: no ledger check")
}

// A quote is not a legal record until it is accepted: none is created for an erased customer, and the
// refusal names no customer.
func TestCreateQuote_AfterTheEraseIsRefusedAndWritesNothing(t *testing.T) {
	db := setupDB(t)
	customer := "cust-" + uuid.NewString()
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))
	q := newQuote(customer, t0)
	started := auditMark(t, db)

	err := newRepo(t, db).CreateQuote(asCustomer(customer), q)

	require.ErrorIs(t, err, domain.ErrCartNotPriced)
	assert.NotContains(t, err.Error(), customer)
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM quotes WHERE id = ?`, q.ID))
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE action_tstamp_clk > ? AND user_name = ?`, started, customer))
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
			cart := newCart("cart-"+uuid.NewString(), 1, 10)
			q := newQuote("cust-"+uuid.NewString(), t0)

			err := repo.UpsertPricedCart(context.Background(), cart)
			require.ErrorIs(t, err, errInjected)
			assert.Zero(t, countOf(t, db, `SELECT count(*) FROM priced_carts WHERE cart_id = ?`, cart.CartID))

			err = repo.CreateQuote(context.Background(), q)
			require.ErrorIs(t, err, errInjected)
			assert.Contains(t, err.Error(), "db create quote failed")
			assert.Zero(t, countOf(t, db, `SELECT count(*) FROM quotes WHERE id = ?`, q.ID))
		})
	}
}

// A change to a quote that was anonymised (its customer link is a tombstone id) is a write of the
// system: the acting user of the call is the customer (a self-service session), and the audit row
// would otherwise name them where no later erase delivery would redact it (it names the tombstone).
func TestLateWrites_OnAnAnonymisedQuoteAreAuditedAsTheSystem(t *testing.T) {
	for _, tc := range []struct {
		name  string
		act   func(repo writer, ctx context.Context, id string) error
		state string
	}{
		{"accept", func(r writer, ctx context.Context, id string) error {
			return r.MarkAccepted(ctx, id, t0, acceptedEvent)
		}, domain.StateAccepted},
		{"reject", func(r writer, ctx context.Context, id string) error {
			return r.MarkClosed(ctx, id, domain.StateRejected, t0)
		}, domain.StateRejected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupDB(t)
			customer := "cust-alice-" + uuid.NewString()
			// What is left after an erase that raced a create: an approved quote under a tombstone id.
			q := newQuote(erasure.NewTombstoneID(), t0)
			require.NoError(t, newRepo(t, db).CreateQuote(context.Background(), q))
			started := auditMark(t, db)

			require.NoError(t, tc.act(newRepo(t, db), asCustomer(customer), q.ID))

			assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE action_tstamp_clk > ? AND user_name = ?`, started, customer))
			assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = 'system.quote' AND action = 'U' AND new_data->>'id' = ? AND new_data->>'state' = ?`, q.ID, tc.state))
			assert.Zero(t, countOf(t, db, `SELECT count(*) FROM outbox_events WHERE payload::text LIKE ?`, "%"+customer+"%"))
		})
	}
}

func TestLateWrites_ALockFailureOnAQuoteIsReported(t *testing.T) {
	db := setupDB(t)
	q := newQuote("cust-"+uuid.NewString(), t0)
	require.NoError(t, newRepo(t, db).CreateQuote(context.Background(), q))
	failRowOf(t, db, "quotes")

	err := newRepo(t, db).MarkClosed(context.Background(), q.ID, domain.StateRejected, t0)
	require.ErrorIs(t, err, errInjected)
	err = newRepo(t, db).MarkAccepted(context.Background(), q.ID, t0, acceptedEvent)
	require.ErrorIs(t, err, errInjected)
}

func TestLateWrites_ASystemUserSettingFailureIsReported(t *testing.T) {
	db := setupDB(t)
	q := newQuote(erasure.NewTombstoneID(), t0)
	require.NoError(t, newRepo(t, db).CreateQuote(context.Background(), q))
	// The first set_config is the transaction's user; the failure is the second one, the switch.
	var calls int
	require.NoError(t, db.Callback().Raw().Before("gorm:raw").Register("fail:switch", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "set_config") {
			calls++
			if calls == 2 {
				_ = tx.AddError(errInjected)
			}
		}
	}))

	err := newRepo(t, db).MarkClosed(context.Background(), q.ID, domain.StateRejected, t0)

	require.ErrorIs(t, err, errInjected)
}

// An erase and an accept of the same quote take turns: the erase locks the customer's quotes before it
// decides which are accepted, so a quote accepted a moment ago is anonymised, not deleted, and none
// that is accepted keeps the customer's id.
func TestEraseCustomer_WaitsForAnAcceptThatIsCommitting(t *testing.T) {
	db := setupDB(t)
	customer := "cust-" + uuid.NewString()
	q := newQuote(customer, t0)
	require.NoError(t, newRepo(t, db).CreateQuote(context.Background(), q))

	accept := db.Begin()
	require.NoError(t, accept.Error)
	require.NoError(t, accept.Exec(`UPDATE quotes SET state = 'accepted', accepted_at = now() WHERE id = ?`, q.ID).Error)
	done := make(chan error, 1)
	go func() { done <- newEraser(t, db).EraseCustomer(context.Background(), customer) }()
	require.Eventually(t, func() bool {
		return countOf(t, db, `SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE '%quotes%FOR UPDATE%'`) > 0
	}, 10*time.Second, 20*time.Millisecond, "the erase waits for the accept")
	require.NoError(t, accept.Commit().Error)
	require.NoError(t, <-done)

	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM quotes WHERE id = ?`, q.ID), "the accepted quote is kept")
	assert.True(t, erasure.IsTombstoneID(customerOf(t, db, q.ID)))
}

// An erase and priced carts of the same customer take turns, so the cart that commits second sees the
// other: no priced cart under the real id survives the erase.
func TestEraseCustomer_ConcurrentPricedCartsNeverLeaveACartUnderTheRealId(t *testing.T) {
	db := setupDB(t)
	repo := newRepo(t, db)
	customer := "cust-" + uuid.NewString()
	eraser := newEraser(t, db)
	done := make(chan error, 9)
	for range 8 {
		go func() {
			cart := newCart("cart-"+uuid.NewString(), 1, 10)
			cart.CustomerID = customer
			done <- repo.UpsertPricedCart(context.Background(), cart)
		}()
	}
	go func() { done <- eraser.EraseCustomer(context.Background(), customer) }()
	for range 9 {
		require.NoError(t, <-done)
	}

	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM priced_carts WHERE customer_id = ?`, customer))
}

// The erasure migrations are the kit's templates, rendered once and committed: a template change in
// pkg/erasure that is not regenerated here would leave this service on the old SQL.
func TestErasureMigrations_AreTheKitsTemplatesRendered(t *testing.T) {
	dir := "../../../internal/infrastructure/postgres/migrations/"
	read := func(name string) string {
		b, err := os.ReadFile(dir + name)
		require.NoError(t, err)
		return string(b)
	}
	up, down := erasure.LedgerMigration()
	assert.Equal(t, up, read("000006_erased_customers.up.sql"))
	assert.Equal(t, down, read("000006_erased_customers.down.sql"))

	auditUp, auditDown, err := erasure.AuditRedactMigration(auditRedactConfig())
	require.NoError(t, err)
	assert.Equal(t, auditUp, read("000007_audit_redact.up.sql"))
	assert.Equal(t, auditDown, read("000007_audit_redact.down.sql"))
}

// auditRedactConfig is what this service decides about the audit redaction: what a redacted
// quotes row keeps. 000007 renders it as is; 000008 renders it with the opt-in.
func auditRedactConfig() erasure.AuditRedactConfig {
	return erasure.AuditRedactConfig{
		AppRole: "current_user",
		Tables: []erasure.AuditTable{{Name: "quotes", Keep: []string{
			"id", "cart_id", "cart_version", "state", "items", "net_amount", "tax_amount", "gross_amount", "tax_rate",
			"currency", "one_time", "valid_until", "accepted_at", "created_at", "updated_at"}}},
	}
}

// 000008 re-creates audit.redact_subject with PseudonymiseActor (PERSONAL_DATA.md 4.8): the same
// whitelist rendered with the opt-in, as a new migration because 000007 is applied. Its down
// restores the body 000007 created, so it is 000007's up.
func TestErasureMigration000008_IsTheKitsTemplateWithTheOptIn(t *testing.T) {
	dir := "../../../internal/infrastructure/postgres/migrations/"
	read := func(name string) string {
		b, err := os.ReadFile(dir + name)
		require.NoError(t, err)
		return string(b)
	}
	cfg := auditRedactConfig()
	cfg.PseudonymiseActor = true
	up, _, err := erasure.AuditRedactMigration(cfg)
	require.NoError(t, err)
	assert.Equal(t, up, read("000008_audit_redact_pseudonymise_actor.up.sql"))
	assert.Contains(t, up, "PseudonymiseActor is on")
	assert.Equal(t, read("000007_audit_redact.up.sql"), read("000008_audit_redact_pseudonymise_actor.down.sql"), "down restores the previous body")
}

// 000009 to 000012 adopt the kit's indexed lookup of audit.redact_subject (task
// real-gdpr-erasure-audit-redact-index-quote): one CREATE INDEX CONCURRENTLY file per index, in the
// kit's order, then the function re-rendered with IndexedLookup. The files are exactly the kit's
// rendering, so a hand edit or a changed template shows here.
func TestMigrations000009To000012AreTheKitsIndexedLookup(t *testing.T) {
	dir := "../../../internal/infrastructure/postgres/migrations/"
	read := func(name string) string {
		b, err := os.ReadFile(dir + name)
		require.NoError(t, err)
		return string(b)
	}
	cfg := auditRedactConfig()
	// PseudonymiseActor is on, as when 000008 was rendered: the function redacts user_name = subject,
	// so the kit also renders the user_name index (000011). Three index files, not two.
	cfg.PseudonymiseActor = true
	ms, err := erasure.AuditRedactIndexMigrations(cfg)
	require.NoError(t, err)
	require.Len(t, ms, 3, "customer_id original and new, and user_name")
	for i, m := range ms {
		base := fmt.Sprintf("%06d_%s", 9+i, m.Name)
		assert.Equal(t, m.Up, read(base+".up.sql"))
		assert.Equal(t, m.Down, read(base+".down.sql"))
	}
	cfg.IndexedLookup = true
	up, _, err := erasure.AuditRedactMigration(cfg)
	require.NoError(t, err)
	assert.Equal(t, up, read("000012_audit_redact_indexed_lookup.up.sql"))
	assert.Equal(t, read("000008_audit_redact_pseudonymise_actor.up.sql"), read("000012_audit_redact_indexed_lookup.down.sql"), "down restores the previous body")
}

// From version 8 with audit rows in place, 000009 to 000012 build valid indexes and an erase redacts
// exactly the rows the unindexed function did; walking down to 8 and erasing again (the older
// function, the indexes dropped) redacts the same.
func TestMigrations000009To000012_IndexesAreValidAndEraseRedactsTheSameRows(t *testing.T) {
	run := func(name string, up bool) []string {
		url := freshDBURL(t, name)
		m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", url)
		require.NoError(t, err)
		t.Cleanup(func() { _, _ = m.Close() })
		db := openGorm(t, url)
		require.NoError(t, m.Migrate(8))
		customer := "cust-" + uuid.NewString()
		s := seeded(t, db, customer)
		require.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions`))
		if up {
			require.NoError(t, m.Up())
			assert.EqualValues(t, 3, countOf(t, db, `SELECT count(*) FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
				JOIN pg_namespace n ON n.oid = c.relnamespace
				WHERE n.nspname = 'audit' AND c.relname LIKE 'audit_redact_%' AND i.indisvalid AND i.indisready`), "the three indexes are valid")
		}
		require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))
		assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE original_data::text LIKE '%'||?||'%' OR new_data::text LIKE '%'||?||'%' OR user_name = ?`, customer, customer, customer))
		var rows []string
		require.NoError(t, db.Raw(`SELECT table_name || ':' || action || ':' || (user_name LIKE 'erased-%')::text || ':' || (coalesce(new_data, original_data) ->> 'redacted' IS NOT NULL)::text
			FROM audit.logged_actions WHERE coalesce(new_data, original_data) ->> 'id' IN (?, ?, ?, ?) OR table_name <> 'quotes' ORDER BY 1`,
			s.open.ID, s.accepted.ID, s.publishedAccepted.ID, s.other.ID).Scan(&rows).Error)
		return rows
	}
	indexed := run("erase_indexed", true)
	scanning := run("erase_scanning", false)
	assert.NotEmpty(t, indexed)
	assert.Equal(t, scanning, indexed, "the indexed function redacts the same rows")
}

// The function migration's down restores the scanning body and the index downs drop the indexes:
// nothing is lost, and the older function works with the indexes in place.
func TestMigrations000009To000012_WalkDownAndUp(t *testing.T) {
	url := freshDBURL(t, "index_roundtrip")
	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	db := openGorm(t, url)
	indexes := func() int64 {
		return countOf(t, db, `SELECT count(*) FROM pg_indexes WHERE schemaname = 'audit' AND indexname LIKE 'audit_redact_%'`)
	}
	body := func() string {
		var b string
		require.NoError(t, db.Raw(`SELECT prosrc FROM pg_proc WHERE proname = 'redact_subject'`).Scan(&b).Error)
		return b
	}
	const indexedMark = "a.original_data ->> 'customer_id' = p_subject OR"
	require.NoError(t, m.Up())
	assert.EqualValues(t, 3, indexes())
	assert.Contains(t, body(), indexedMark)
	require.NoError(t, m.Steps(-1))
	assert.EqualValues(t, 3, indexes(), "rolling back the function keeps the indexes, the older function works with them")
	assert.NotContains(t, body(), indexedMark, "the scanning body is back")
	require.NoError(t, m.Steps(1))
	assert.Contains(t, body(), indexedMark)
	require.NoError(t, m.Steps(-4))
	assert.Zero(t, indexes())
	require.NoError(t, m.Up())
	assert.EqualValues(t, 3, indexes())
}

// The erase pseudonymises the audit user_name of the customer's own self-service writes
// (PERSONAL_DATA.md 4.8, owner decision 2026-12-29): the customer's pre-erase row gets the tombstone
// id, a staff name stays. The near-miss actor differs only in case and sits on a row that is found
// by its data: it is a different user, so its name stays (an exact match, not lower()).
func TestEraseCustomer_PseudonymisesTheCustomersOwnAuditUserNameAndKeepsOthers(t *testing.T) {
	db := setupDB(t)
	repo := newRepo(t, db)
	customer := "cust-" + uuid.NewString()
	nearMiss := strings.ToUpper(customer)
	require.NotEqual(t, customer, nearMiss)

	quotes := map[string]domain.Quote{} // the actor the row was written as -> the quote
	for _, actor := range []string{customer, "staff.bob", nearMiss} {
		q := newQuote(customer, t0)
		ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, actor)
		require.NoError(t, repo.CreateQuote(ctx, q))
		quotes[actor] = q
	}
	userName := func(actor string) string {
		var u string
		require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'quotes' AND action = 'I' AND new_data->>'id' = ?`,
			quotes[actor].ID).Scan(&u).Error)
		return u
	}
	require.Equal(t, customer, userName(customer), "the fixture wrote the row as the customer")
	// An accepted quote is kept anonymised: its tombstone id is the one the audit rows name.
	require.NoError(t, repo.MarkAccepted(context.Background(), quotes["staff.bob"].ID, t0, func(q domain.Quote) domain.OutboxEvent {
		return domain.AcceptedEvent(uuid.NewString(), q, time.Now())
	}))

	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))

	tombstone := customerOf(t, db, quotes["staff.bob"].ID)
	require.True(t, erasure.IsTombstoneID(tombstone), tombstone)
	assert.Equal(t, tombstone, userName(customer), "the customer's own write names the tombstone")
	assert.Equal(t, "staff.bob", userName("staff.bob"), "staff on the customer's quote stays")
	assert.Equal(t, nearMiss, userName(nearMiss), "a name that differs in case is another user")
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, customer))
}

// The outbox status column has no CHECK constraint, so the terminal status the scrub writes (DEAD)
// needs no status migration (erasure.OutboxStatusMigration is for services that constrain it).
func TestOutboxStatus_IsUnconstrainedSoDeadNeedsNoMigration(t *testing.T) {
	db := setupDB(t)
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM pg_constraint c JOIN pg_class r ON r.oid = c.conrelid
		WHERE r.relname = 'outbox_events' AND c.contype = 'c'`))
	assert.Equal(t, erasure.TerminalOutboxStatus, domain.OutboxStatusDead)
	require.NoError(t, db.Exec(`INSERT INTO outbox_events (id, topic, payload, status) VALUES (gen_random_uuid(), 't', '{}', ?)`, domain.OutboxStatusDead).Error)
}

// 000006 and 000007 go up and down: the ledger table and the redaction functions come and go, and the
// audit schema the quote table's trigger writes to stays.
func TestMigrations000006And000007_DownThenUpRoundTrip(t *testing.T) {
	url := freshDBURL(t, "migration_erasure")
	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	db := openGorm(t, url)
	ledger := func() int64 {
		return countOf(t, db, `SELECT count(*) FROM information_schema.tables WHERE table_name = 'erased_customers'`)
	}
	redact := func() int64 {
		return countOf(t, db, `SELECT count(*) FROM pg_proc WHERE proname IN ('redact_subject', 'redact_row')`)
	}

	require.NoError(t, m.Up())
	assert.EqualValues(t, 1, ledger())
	assert.EqualValues(t, 2, redact())

	require.NoError(t, m.Steps(-7), "000012 to 000006 down")
	assert.Zero(t, ledger())
	assert.Zero(t, redact())
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM information_schema.tables WHERE table_schema = 'audit' AND table_name = 'logged_actions'`))

	require.NoError(t, m.Steps(7), "all up again")
	assert.EqualValues(t, 1, ledger())
	assert.EqualValues(t, 2, redact())
}

// The actor is canonicalised when recorded (audituser.FromContext): a uuid customer id that reached the
// service in upper case, braced or unhyphenated is audited lower case and hyphenated, so the erase's
// exact audit.user_name match pseudonymises it; a non-uuid actor is recorded as given.
func TestAuditActor_AUuidCustomerInAnyFormIsPseudonymisedOnErase(t *testing.T) {
	db := setupDB(t)
	repo := newRepo(t, db)
	customer := uuid.NewString()
	var ids []string
	for name, actor := range map[string]string{
		"upper case": strings.ToUpper(customer), "braced": "{" + customer + "}", "unhyphenated": strings.ReplaceAll(customer, "-", ""),
	} {
		q := newQuote(customer, t0)
		ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, actor)
		require.NoError(t, repo.CreateQuote(ctx, q), name)
		ids = append(ids, q.ID)
		var u string
		require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'quotes' AND action = 'I' AND new_data->>'id' = ?`, q.ID).Scan(&u).Error)
		assert.Equal(t, customer, u, name)
	}
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))
	for _, id := range ids {
		var rows int64
		require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE new_data->>'id' = ? AND user_name = ?`, id, customer).Scan(&rows).Error)
		assert.Zero(t, rows)
	}
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, customer))
}
