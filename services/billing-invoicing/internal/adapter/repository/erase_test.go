package repository_test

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

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/services/billing-invoicing/internal/adapter/repository"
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

var errCommit = errors.New("commit failed")

func sqlOf(t *testing.T, db *gorm.DB) *sql.DB {
	t.Helper()
	s, err := db.DB()
	require.NoError(t, err)
	return s
}

func newEraser(t *testing.T, db *gorm.DB) *repository.Eraser {
	t.Helper()
	return repository.NewEraser(sqlOf(t, db), testKeys(t), outboxRetention)
}

func count(t *testing.T, db *gorm.DB, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, db.Raw(query, args...).Scan(&n).Error)
	return n
}

type outboxRow struct{ status, payload, headers string }

func rowOf(t *testing.T, db *gorm.DB, id string) outboxRow {
	t.Helper()
	var r struct {
		Status, Payload string
		Headers         *string
	}
	require.NoError(t, db.Raw(`SELECT status, payload::text AS payload, headers::text AS headers FROM outbox_events WHERE id = ?`, id).Scan(&r).Error)
	h := ""
	if r.Headers != nil {
		h = *r.Headers
	}
	return outboxRow{status: r.Status, payload: r.Payload, headers: h}
}

func confirmations(t *testing.T, db *gorm.DB, ref string) []erasure.Confirmation {
	t.Helper()
	var raws []string
	require.NoError(t, db.Raw(`SELECT payload::text FROM outbox_events WHERE routing_key = ? AND payload->>'customerRef' = ? ORDER BY created_at, id`,
		erasure.ConfirmationRoutingKey, ref).Scan(&raws).Error)
	var out []erasure.Confirmation
	for _, raw := range raws {
		var c erasure.Confirmation
		require.NoError(t, json.Unmarshal([]byte(raw), &c))
		out = append(out, c)
	}
	return out
}

// seed is the outbox rows of one customer and of bystanders.
type seed struct {
	pending, failed, dead, published, old string // the customer's, each naming it in the payload
	billingOnly                           string // names it as billingAccountId only
	headerOnly                            string // payload names no one, header user is the customer
	staff, other                          string // staff header, another customer's row
}

func insertEvent(t *testing.T, db *gorm.DB, status string, age time.Duration, payload, headers string) string {
	t.Helper()
	id := uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO outbox_events (id, routing_key, payload, headers, status, created_at)
		VALUES (?, 'evt.bill.issued', ?::jsonb, ?::jsonb, ?, now() - ?::interval)`,
		id, payload, headers, status, erasure.IntervalArg(age)).Error)
	return id
}

func seeded(t *testing.T, db *gorm.DB, customer string) seed {
	t.Helper()
	named := `{"billId":"b","customerId":"` + customer + `","billingAccountId":"` + customer + `"}`
	hdr := `{"X-User-ID":"staff-1","X-Correlation-ID":"c"}`
	return seed{
		pending:     insertEvent(t, db, "PENDING", time.Hour, named, `{"X-User-ID":"`+customer+`","X-Correlation-ID":"c"}`),
		failed:      insertEvent(t, db, "FAILED", time.Hour, named, hdr),
		dead:        insertEvent(t, db, "DEAD", time.Hour, named, hdr),
		published:   insertEvent(t, db, "PUBLISHED", time.Hour, named, hdr),
		old:         insertEvent(t, db, "PUBLISHED", 30*24*time.Hour, named, hdr),
		billingOnly: insertEvent(t, db, "PENDING", time.Hour, `{"billingAccountId":"`+customer+`"}`, hdr),
		headerOnly:  insertEvent(t, db, "PENDING", time.Hour, `{"billId":"x"}`, `{"X-User-ID":"`+customer+`","X-Correlation-ID":"c"}`),
		staff:       insertEvent(t, db, "PENDING", time.Hour, `{"billId":"y"}`, hdr),
		other:       insertEvent(t, db, "PENDING", time.Hour, `{"customerId":"`+uuid.NewString()+`"}`, hdr),
	}
}

func TestEraseCustomer_ScrubsTheOutboxRowsNamingTheCustomerAndConfirms(t *testing.T) {
	db := newDB(t)
	customer := uuid.NewString()
	s := seeded(t, db, customer)

	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))

	// Waiting rows lose their payload and are never relayed; a recent published row loses its
	// payload; an old published row is the pruner's.
	for _, id := range []string{s.pending, s.failed, s.billingOnly} {
		r := rowOf(t, db, id)
		assert.Equal(t, "DEAD", r.status)
		assert.JSONEq(t, `{"redacted": true}`, r.payload)
	}
	dead := rowOf(t, db, s.dead)
	assert.Equal(t, "DEAD", dead.status)
	assert.JSONEq(t, `{"redacted": true}`, dead.payload)
	published := rowOf(t, db, s.published)
	assert.Equal(t, "PUBLISHED", published.status)
	assert.JSONEq(t, `{"redacted": true}`, published.payload)
	assert.Contains(t, rowOf(t, db, s.old).payload, customer, "past the retention: the pruner's")

	// The customer as the acting user is dropped from the headers; the correlation id and a staff
	// user stay; a row that names no one is relayed as it was.
	assert.NotContains(t, rowOf(t, db, s.pending).headers, customer)
	assert.JSONEq(t, `{"X-Correlation-ID":"c"}`, rowOf(t, db, s.headerOnly).headers)
	assert.Equal(t, "PENDING", rowOf(t, db, s.headerOnly).status)
	staff := rowOf(t, db, s.staff)
	assert.Equal(t, "PENDING", staff.status)
	assert.Contains(t, staff.headers, "staff-1")
	other := rowOf(t, db, s.other)
	assert.Equal(t, "PENDING", other.status)
	assert.NotContains(t, other.payload, "redacted")

	// The tombstone and the confirmation, which never carries the id.
	ref := testKeys(t).CustomerRef(customer)
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, ref))
	got := confirmations(t, db, ref)
	require.Len(t, got, 1)
	assert.Equal(t, erasure.OutcomeErased, got[0].Outcome)
	assert.Equal(t, repository.ServiceName, got[0].Service)
	assert.EqualValues(t, 5, got[0].Counts["outbox_events"], "pending, failed, billing-only, dead and the recent published")
	assert.EqualValues(t, 2, got[0].Counts["outbox_events.headers"], "the pending row and the header-only one")
	assert.Zero(t, got[0].Counts["ledger_rows_retained"])
	raw, err := json.Marshal(got[0])
	require.NoError(t, err)
	assert.NotContains(t, string(raw), customer)
	var conf struct {
		Status, Headers string
	}
	require.NoError(t, db.Raw(`SELECT status, headers::text AS headers FROM outbox_events WHERE routing_key = ? AND payload->>'customerRef' = ?`,
		erasure.ConfirmationRoutingKey, ref).Scan(&conf).Error)
	assert.Equal(t, "PENDING", conf.Status, "the relay publishes it")
	assert.JSONEq(t, `{}`, conf.Headers, "no user")
}

func TestEraseCustomer_LedgerRowsStayAndTheConfirmationSaysRetained(t *testing.T) {
	db := newDB(t)
	ctx := context.Background()
	customer, other := uuid.NewString(), uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO bills (id, billing_account_id, period, period_start, period_end, currency, net_minor, tax_minor, gross_minor, bill_date)
		VALUES (?, ?, '2026-12', now(), now(), 'EUR', 100, 20, 120, now())`, uuid.NewString(), customer).Error)
	require.NoError(t, db.Exec(`INSERT INTO terminated_items (billing_account_id, order_id, item_key, terminated_at, termination_order_id)
		VALUES (?, 'o', 'i', now(), 't')`, customer).Error)
	require.NoError(t, db.Exec(`INSERT INTO terminated_items (billing_account_id, order_id, item_key, terminated_at, termination_order_id)
		VALUES (?, 'o', 'i', now(), 't')`, other).Error)

	require.NoError(t, newEraser(t, db).EraseCustomer(ctx, customer))

	got := confirmations(t, db, testKeys(t).CustomerRef(customer))
	require.Len(t, got, 1)
	assert.Equal(t, erasure.OutcomeRetained, got[0].Outcome)
	assert.EqualValues(t, 2, got[0].Counts["ledger_rows_retained"], "the bill and the terminated item; not the other customer's")
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM bills WHERE billing_account_id = ?`, customer), "the ledger is kept")
}

func TestEraseCustomer_SecondDeliveryUnknownAndOddIds(t *testing.T) {
	db := newDB(t)
	ctx := context.Background()

	t.Run("a second delivery changes nothing and confirms again as nothing_found", func(t *testing.T) {
		customer := uuid.NewString()
		seeded(t, db, customer)
		eraser := newEraser(t, db)
		require.NoError(t, eraser.EraseCustomer(ctx, customer))
		require.NoError(t, eraser.EraseCustomer(ctx, customer))

		ref := testKeys(t).CustomerRef(customer)
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, ref))
		got := confirmations(t, db, ref)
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
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys(t).CustomerRef(customer)))
	})

	t.Run("an id in another form is erased by its canonical id", func(t *testing.T) {
		customer := uuid.NewString()
		s := seeded(t, db, customer)
		require.NoError(t, newEraser(t, db).EraseCustomer(ctx, "{"+strings.ToUpper(customer)+"}"))
		assert.Equal(t, "DEAD", rowOf(t, db, s.pending).status)
	})

	t.Run("a blank id is refused and changes nothing", func(t *testing.T) {
		err := newEraser(t, db).EraseCustomer(ctx, " ")
		require.ErrorIs(t, err, erasure.ErrInvalidCustomerID)
		assert.Zero(t, count(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys(t).CustomerRef(" ")))
	})
}

func TestEraseCustomer_FailureLeavesTheCustomerWhole(t *testing.T) {
	db := newDB(t)
	ctx := context.Background()
	for _, tc := range []struct{ name, needle string }{
		{"outbox scrub", "redacted"},
		{"outbox headers", "SET headers = headers"},
		{"ledger count", "FROM bills"},
		{"tombstone", "INSERT INTO erased_customers"},
		{"confirmation", "INSERT INTO outbox_events"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			customer := uuid.NewString()
			s := seeded(t, db, customer)
			eraser := newEraser(t, db)
			eraser.FailOn(sqlOf(t, db), tc.needle)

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
		eraser.FailCommit(sqlOf(t, db), errCommit)
		require.ErrorIs(t, eraser.EraseCustomer(ctx, customer), errCommit)
		assertWhole(t, db, customer, s)
	})

	t.Run("begin", func(t *testing.T) {
		eraser := newEraser(t, db)
		eraser.FailBegin(errCommit)
		require.ErrorIs(t, eraser.EraseCustomer(ctx, uuid.NewString()), errCommit)
	})
}

func assertWhole(t *testing.T, db *gorm.DB, customer string, s seed) {
	t.Helper()
	assert.Equal(t, "PENDING", rowOf(t, db, s.pending).status, "rolled back")
	assert.Contains(t, rowOf(t, db, s.pending).payload, customer)
	assert.Contains(t, rowOf(t, db, s.pending).headers, customer)
	ref := testKeys(t).CustomerRef(customer)
	assert.Empty(t, confirmations(t, db, ref))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, ref))
}

// The ledger migration is the kit's template with the lock timeout the migration rules ask for.
func TestErasureMigration_IsTheKitsTemplate(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile("migrations/" + name)
		require.NoError(t, err)
		return string(b)
	}
	const lock = "SET LOCAL lock_timeout = '5s';\n\n"
	up, down := erasure.LedgerMigration()
	assert.Equal(t, lock+up, read("000013_erased_customers.up.sql"))
	assert.Equal(t, "-- LOSSY: drops the tombstone ledger; it is rebuilt only by running the erase again.\n"+lock+down,
		read("000013_erased_customers.down.sql"))
}

func TestMigration000013_DownThenUpRoundTrip(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	db := openDB(t, url)
	require.NoError(t, repository.Steps(url, -1))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM information_schema.tables WHERE table_name = 'erased_customers'`))
	require.NoError(t, repository.Steps(url, 1))
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM information_schema.tables WHERE table_name = 'erased_customers'`))
}

// DEAD is the status the kit's scrub moves a pending row to, and the relay never claims it.
func TestOutboxStatusDead_IsTheKitsTerminalStatus(t *testing.T) {
	assert.Equal(t, erasure.TerminalOutboxStatus, string(repository.StatusDead))
	assert.Equal(t, "billing-invoicing", repository.ServiceName)
}
