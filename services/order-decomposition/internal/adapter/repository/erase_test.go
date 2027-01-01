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

	"github.com/golang-migrate/migrate/v4"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/order-decomposition/internal/adapter/repository"
	"tmf/services/order-decomposition/internal/core/domain"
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

// guardedRepo is the repository with the ledger check on, as the service runs with the erasure
// consumer enabled.
func guardedRepo(t *testing.T, db *gorm.DB) interface {
	SaveDecomposition(context.Context, domain.Decomposition, func(domain.Decomposition) *domain.OutboxEvent) (bool, error)
} {
	t.Helper()
	return repository.NewRepository(db, repository.WithErasureKeys(testKeys(t)))
}

func asUser(user string) context.Context {
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, user)
	return context.WithValue(ctx, rabbitmq.ContextKeyCorrelationID, "corr")
}

func count(t *testing.T, db *gorm.DB, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, db.Raw(query, args...).Scan(&n).Error)
	return n
}

// placeOrder is a decomposition of the customer whose CFS item carries the place id and a QoS.
func placeOrder(customer string) (domain.Decomposition, func(domain.Decomposition) *domain.OutboxEvent) {
	orderID := uuid.NewString()
	d := newDecomposition(orderID)
	d.CustomerID = customer
	d.ServiceOrder.CustomerID = customer
	d.ServiceOrder.Items[0].Service.ServiceCharacteristic = []domain.ServiceCharacteristic{
		{Name: "QoS", Value: "BE"}, {Name: domain.SiteIDCharacteristic, Value: "Addr_55"},
	}
	d.ServiceOrder.Items = append(d.ServiceOrder.Items, domain.ServiceOrderItem{ID: "1.2", Action: "add"})
	return d, func(d domain.Decomposition) *domain.OutboxEvent {
		payload, _ := json.Marshal(d.ServiceOrder)
		return &domain.OutboxEvent{
			ID: uuid.NewString(), Topic: domain.TopicServiceOrderCreate, Payload: payload,
			Status: domain.OutboxStatusPending, CreatedAt: t0,
		}
	}
}

type seed struct {
	orderID, pending, published, old, dead, headerOnly, staff string
	orders                                                    []string // every decomposition of the customer
	otherOrder                                                string   // another customer's
}

// seeded stores, as the customer, two orders with a place id and their commands (pending), a
// published command younger than the retention and one older, a DEAD one and a row that names the
// customer only as the acting user; a staff member's row; and an order and a row of another customer.
func seeded(t *testing.T, db *gorm.DB, customer string) seed {
	t.Helper()
	repo := repository.NewRepository(db)
	var s seed
	for i := range 2 {
		d, build := placeOrder(customer)
		stored, err := repo.SaveDecomposition(asUser(customer), d, build)
		require.NoError(t, err)
		require.True(t, stored)
		s.orders = append(s.orders, d.OrderID)
		if i == 0 {
			s.orderID = d.OrderID
			s.pending = outboxRows(t, db, d.OrderID)[0].ID
		}
	}
	mk := func(status string, age time.Duration) string {
		d, build := placeOrder(customer)
		_, err := repo.SaveDecomposition(asUser(customer), d, build)
		require.NoError(t, err)
		s.orders = append(s.orders, d.OrderID)
		id := outboxRows(t, db, d.OrderID)[0].ID
		require.NoError(t, db.Exec(`UPDATE outbox_events SET status = ?, created_at = ? WHERE id = ?`,
			status, time.Now().UTC().Add(-age), id).Error)
		return id
	}
	s.published = mk(domain.OutboxStatusPublished, time.Hour)
	s.old = mk(domain.OutboxStatusPublished, 100*24*time.Hour)
	s.dead = mk(domain.OutboxStatusDead, 0)
	// A row that carries the customer only in its headers (the payload names someone else).
	s.headerOnly = uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO outbox_events (id, topic, payload, headers) VALUES (?, 'cmd.other', '{"a":1}', ?)`,
		s.headerOnly, `{"user":"`+customer+`","X-User-ID":"`+customer+`","X-Correlation-ID":"c"}`).Error)
	sd, sbuild := placeOrder("cust-staff-" + uuid.NewString())
	_, err := repo.SaveDecomposition(asUser("staff-1"), sd, sbuild)
	require.NoError(t, err)
	s.staff = outboxRows(t, db, sd.OrderID)[0].ID
	od, obuild := placeOrder(uuid.NewString())
	_, err = repo.SaveDecomposition(asUser(od.CustomerID), od, obuild)
	require.NoError(t, err)
	s.otherOrder = od.OrderID
	return s
}

type outboxRow struct {
	status, payload, headers string
}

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
	require.NoError(t, db.Raw(`SELECT payload::text FROM outbox_events WHERE topic = ? AND payload->>'customerRef' = ? ORDER BY created_at, id`,
		erasure.ConfirmationRoutingKey, ref).Scan(&raws).Error)
	var out []erasure.Confirmation
	for _, raw := range raws {
		var c erasure.Confirmation
		require.NoError(t, json.Unmarshal([]byte(raw), &c))
		out = append(out, c)
	}
	return out
}

func TestEraseCustomer_AnonymisesTheDecompositionsRedactsTheAuditScrubsTheOutboxAndConfirms(t *testing.T) {
	db := setupDB(t)
	customer := uuid.NewString()
	s := seeded(t, db, customer)
	ctx := context.Background()

	require.NoError(t, newEraser(t, db).EraseCustomer(ctx, customer))

	// The legal record stays, with no customer link and no place id.
	assert.Zero(t, count(t, db, `SELECT count(*) FROM decompositions WHERE customer_id = ?`, customer))
	var row repository.DecompositionTable
	require.NoError(t, db.First(&row, "order_id = ?", s.orderID).Error)
	assert.True(t, strings.HasPrefix(row.CustomerID, "erased-"), row.CustomerID)
	var so struct {
		CustomerID string `json:"customerId"`
		OrderID    string `json:"orderId"`
		Items      []struct {
			ID      string `json:"id"`
			Service struct {
				Chars []domain.ServiceCharacteristic `json:"serviceCharacteristic"`
			} `json:"service"`
		} `json:"serviceOrderItem"`
	}
	require.NoError(t, json.Unmarshal([]byte(row.ServiceOrder), &so))
	assert.Equal(t, row.CustomerID, so.CustomerID, "the service order names the tombstone")
	assert.Equal(t, s.orderID, so.OrderID)
	require.Len(t, so.Items, 2)
	assert.Equal(t, []domain.ServiceCharacteristic{{Name: "QoS", Value: "BE"}}, so.Items[0].Service.Chars)
	assert.Empty(t, so.Items[1].Service.Chars)
	assert.Equal(t, "saga", row.SagaID)
	assert.JSONEq(t, `["2"]`, row.UnmappedItems)
	assert.Equal(t, 1, count(t, db, `SELECT count(DISTINCT customer_id) FROM decompositions WHERE order_id IN ?`, s.orders),
		"one tombstone id within the service")

	// Another customer's record is untouched, place id included.
	var other repository.DecompositionTable
	require.NoError(t, db.First(&other, "order_id = ?", s.otherOrder).Error)
	assert.False(t, strings.HasPrefix(other.CustomerID, "erased-"))
	assert.Contains(t, other.ServiceOrder, "Addr_55")

	// No audit copy names the customer or the place any more.
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'decompositions' AND (original_data::text LIKE '%' || ? || '%' OR new_data::text LIKE '%' || ? || '%' OR user_name = ?)`, customer, customer, customer))
	assert.Positive(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data->>'redacted' = 'true' AND new_data->>'customer_id' = ?`, row.CustomerID))

	// The outbox: waiting rows lose their payload and are never relayed, a recent published row
	// loses its payload, an old one is the pruner's, the headers lose the customer, others are untouched.
	pending := rowOf(t, db, s.pending)
	assert.Equal(t, domain.OutboxStatusDead, pending.status)
	assert.JSONEq(t, `{"redacted": true}`, pending.payload)
	assert.NotContains(t, pending.headers, customer)
	published := rowOf(t, db, s.published)
	assert.Equal(t, domain.OutboxStatusPublished, published.status)
	assert.JSONEq(t, `{"redacted": true}`, published.payload)
	assert.Contains(t, rowOf(t, db, s.old).payload, customer, "past the retention: the pruner's")
	assert.Equal(t, domain.OutboxStatusDead, rowOf(t, db, s.dead).status)
	assert.JSONEq(t, `{"redacted": true}`, rowOf(t, db, s.dead).payload)
	headerOnly := rowOf(t, db, s.headerOnly)
	assert.Equal(t, domain.OutboxStatusPending, headerOnly.status, "its payload names no one: relayed as it was")
	assert.JSONEq(t, `{"X-Correlation-ID":"c"}`, headerOnly.headers)
	staff := rowOf(t, db, s.staff)
	assert.Equal(t, domain.OutboxStatusPending, staff.status)
	assert.Contains(t, staff.headers, "staff-1")

	// The ledger and the confirmation, which never carries the id.
	ref := testKeys(t).CustomerRef(customer)
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, ref))
	got := confirmations(t, db, ref)
	require.Len(t, got, 1)
	assert.Equal(t, erasure.OutcomeErased, got[0].Outcome)
	assert.Equal(t, repository.ServiceName, got[0].Service)
	assert.EqualValues(t, 5, got[0].Counts["decompositions"])
	assert.Positive(t, got[0].Counts["audit.logged_actions"])
	assert.EqualValues(t, 4, got[0].Counts["outbox_events"], "two pending, the recent published and the dead one; the old published is the pruner's")
	assert.EqualValues(t, 6, got[0].Counts["outbox_events.headers"], "the five rows of the customer's own orders and the header-only one")
	assert.NotContains(t, string(must(json.Marshal(got[0]))), customer)
}

func must(b []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return b
}

func TestEraseCustomer_SecondDeliveryUnknownAndOddIds(t *testing.T) {
	db := setupDB(t)
	ctx := context.Background()

	t.Run("a second delivery changes nothing and confirms again as nothing_found", func(t *testing.T) {
		customer := uuid.NewString()
		s := seeded(t, db, customer)
		eraser := newEraser(t, db)
		require.NoError(t, eraser.EraseCustomer(ctx, customer))
		var tomb string
		require.NoError(t, db.Raw(`SELECT customer_id FROM decompositions WHERE order_id = ?`, s.orderID).Scan(&tomb).Error)

		require.NoError(t, eraser.EraseCustomer(ctx, customer))

		var after string
		require.NoError(t, db.Raw(`SELECT customer_id FROM decompositions WHERE order_id = ?`, s.orderID).Scan(&after).Error)
		assert.Equal(t, tomb, after, "no second tombstone id")
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys(t).CustomerRef(customer)))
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
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys(t).CustomerRef(customer)))
	})

	t.Run("an id in another form is erased by its canonical id", func(t *testing.T) {
		customer := uuid.NewString()
		s := seeded(t, db, customer)
		require.NoError(t, newEraser(t, db).EraseCustomer(ctx, "{"+strings.ToUpper(customer)+"}"))
		assert.Zero(t, count(t, db, `SELECT count(*) FROM decompositions WHERE order_id = ? AND customer_id = ?`, s.orderID, customer))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys(t).CustomerRef(customer)))
	})

	t.Run("a blank id is refused and changes nothing", func(t *testing.T) {
		err := newEraser(t, db).EraseCustomer(ctx, " ")
		require.ErrorIs(t, err, erasure.ErrInvalidCustomerID)
		assert.Zero(t, count(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys(t).CustomerRef(" ")))
	})
}

var errCommit = errors.New("commit failed")

func TestEraseCustomer_FailureLeavesTheCustomerWhole(t *testing.T) {
	db := setupDB(t)
	ctx := context.Background()
	for _, tc := range []struct{ name, needle string }{
		{"user setting", "set_config"},
		{"customer lock", "pg_advisory_xact_lock"},
		{"decomposition update", "UPDATE decompositions"},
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
	assert.Equal(t, 5, count(t, db, `SELECT count(*) FROM decompositions WHERE customer_id = ?`, customer), "rolled back")
	assert.Equal(t, domain.OutboxStatusPending, rowOf(t, db, s.pending).status)
	assert.Contains(t, rowOf(t, db, s.pending).headers, customer)
	assert.Empty(t, confirmations(t, db, testKeys(t).CustomerRef(customer)))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys(t).CustomerRef(customer)))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data->>'redacted' = 'true' AND new_data->>'order_id' = ?`, s.orderID))
}

// The erase is a write of the system whoever is in the context, and it pseudonymises the audit
// user_name of the customer's own writes (PERSONAL_DATA.md 4.8): a staff name stays.
func TestEraseCustomer_RunsAsTheSystemAndPseudonymisesTheActor(t *testing.T) {
	db := setupDB(t)
	customer, other := uuid.NewString(), uuid.NewString()
	seeded(t, db, customer)
	// The customer as the actor of a write that names another customer.
	od, build := placeOrder(other)
	_, err := repository.NewRepository(db).SaveDecomposition(asUser(customer), od, build)
	require.NoError(t, err)
	var started time.Time
	require.NoError(t, db.Raw(`SELECT coalesce(max(action_tstamp_clk), 'epoch'::timestamptz) FROM audit.logged_actions`).Scan(&started).Error)

	require.NoError(t, newEraser(t, db).EraseCustomer(asUser(customer), customer))

	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, customer))
	assert.Positive(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = 'staff-1'`))
	assert.Positive(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name LIKE 'erased-%' AND new_data->>'customer_id' = ?`, other))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE action_tstamp_clk > ? AND user_name <> 'system.order-decomposition' AND action = 'U'`, started), "the erase's own updates are the system's")
	assert.Positive(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE action_tstamp_clk > ? AND user_name = 'system.order-decomposition' AND action = 'U'`, started))
}

// After the erase nothing a late or redelivered event carries can bring the customer back.
func TestLateWrites_AfterTheEraseTheDecompositionIsStoredAnonymised(t *testing.T) {
	db := setupDB(t)
	ctx := context.Background()
	customer := uuid.NewString()
	require.NoError(t, newEraser(t, db).EraseCustomer(ctx, customer))
	repo := guardedRepo(t, db)

	t.Run("the decomposition and its command name a tombstone id of their own, with no place id and no user", func(t *testing.T) {
		d, build := placeOrder(customer)
		stored, err := repo.SaveDecomposition(asUser(customer), d, build)
		require.NoError(t, err)
		assert.True(t, stored)

		assert.Zero(t, count(t, db, `SELECT count(*) FROM decompositions WHERE order_id = ? AND (customer_id = ? OR service_order::text LIKE '%Addr_55%' OR service_order::text LIKE ?)`,
			d.OrderID, customer, "%"+customer+"%"))
		var row repository.DecompositionTable
		require.NoError(t, db.First(&row, "order_id = ?", d.OrderID).Error)
		assert.True(t, strings.HasPrefix(row.CustomerID, "erased-"))
		assert.Contains(t, row.ServiceOrder, row.CustomerID)
		out := outboxRows(t, db, d.OrderID)
		require.Len(t, out, 1)
		assert.NotContains(t, string(out[0].Payload), customer)
		assert.NotContains(t, string(out[0].Payload), "Addr_55")
		assert.JSONEq(t, `{"X-Correlation-ID":"corr"}`, string(out[0].Headers), "no user: the customer's id is the acting user")
		var actor string
		require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'decompositions' AND new_data->>'order_id' = ?`, d.OrderID).Scan(&actor).Error)
		assert.Equal(t, "system.order-decomposition", actor)
	})

	t.Run("a redelivery stores nothing more", func(t *testing.T) {
		d, build := placeOrder(customer)
		_, err := repo.SaveDecomposition(ctx, d, build)
		require.NoError(t, err)
		stored, err := repo.SaveDecomposition(ctx, d, build)
		require.NoError(t, err)
		assert.False(t, stored)
		assert.Len(t, outboxRows(t, db, d.OrderID), 1)
	})

	t.Run("an erased actor writing for a live customer is the system", func(t *testing.T) {
		live := uuid.NewString()
		d, build := placeOrder(live)
		_, err := repo.SaveDecomposition(asUser(customer), d, build)
		require.NoError(t, err)
		var actor string
		require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'decompositions' AND new_data->>'order_id' = ?`, d.OrderID).Scan(&actor).Error)
		assert.Equal(t, "system.order-decomposition", actor)
		assert.JSONEq(t, `{"X-Correlation-ID":"corr"}`, string(outboxRows(t, db, d.OrderID)[0].Headers))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM decompositions WHERE customer_id = ?`, live), "the live customer's own link is kept")
	})

	t.Run("a live customer and a live actor are not blocked", func(t *testing.T) {
		live := uuid.NewString()
		d, build := placeOrder(live)
		_, err := repo.SaveDecomposition(asUser(live), d, build)
		require.NoError(t, err)
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM decompositions WHERE order_id = ? AND customer_id = ? AND service_order::text LIKE '%Addr_55%'`, d.OrderID, live))
		assert.Contains(t, string(outboxRows(t, db, d.OrderID)[0].Headers), live)
	})

	t.Run("without the keys no ledger is read", func(t *testing.T) {
		d, build := placeOrder(customer)
		_, err := repository.NewRepository(db).SaveDecomposition(ctx, d, build)
		require.NoError(t, err)
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM decompositions WHERE order_id = ? AND customer_id = ?`, d.OrderID, customer))
	})
}

func TestLedgerFailuresAreReportedAndStoreNothing(t *testing.T) {
	db := setupDB(t)
	repo := guardedRepo(t, db)
	customer := uuid.NewString()
	require.NoError(t, db.Exec(`ALTER TABLE erased_customers RENAME TO erased_customers_away`).Error)
	t.Cleanup(func() { _ = db.Exec(`ALTER TABLE erased_customers_away RENAME TO erased_customers`).Error })

	d, build := placeOrder(customer)
	_, err := repo.SaveDecomposition(context.Background(), d, build)
	require.ErrorContains(t, err, "check erasure ledger", "the customer's check")
	_, err = repo.SaveDecomposition(asUser(customer), d, build)
	require.ErrorContains(t, err, "check erasure ledger", "the acting user's check")
	assert.Zero(t, count(t, db, `SELECT count(*) FROM decompositions WHERE order_id = ?`, d.OrderID))

	t.Run("a lock that cannot be taken", func(t *testing.T) {
		tx, err := sqlOf(t, db).Begin()
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		_, err = tx.Exec(`SELECT 1/0`)
		require.Error(t, err) // the transaction is aborted: the next statement fails
		_, err = repository.Erased(context.Background(), testKeys(t), tx, customer)
		require.ErrorContains(t, err, "lock customer")
	})

	t.Run("a blank id or no keys has nothing to check", func(t *testing.T) {
		gone, err := repository.Erased(context.Background(), testKeys(t), sqlOf(t, db), "")
		require.NoError(t, err)
		assert.False(t, gone)
		gone, err = repository.Erased(context.Background(), nil, sqlOf(t, db), customer)
		require.NoError(t, err)
		assert.False(t, gone)
	})
}

// A write and the erase of the same customer take turns on the customer's lock: the write that
// commits second sees the other.
func TestErase_AndWritesOfOneCustomerTakeTurns(t *testing.T) {
	db := setupDB(t)
	sqlOf(t, db).SetMaxOpenConns(10)
	ctx := context.Background()
	repo := guardedRepo(t, db)
	blocked := func(done chan error) bool {
		select {
		case err := <-done:
			done <- err // hand the result back for the caller's own check
			return false
		case <-time.After(400 * time.Millisecond):
			return true
		}
	}

	t.Run("a write waits for an erase that is committing and then stores the record anonymised", func(t *testing.T) {
		customer := uuid.NewString()
		ref := testKeys(t).CustomerRef(customer)
		tx, err := sqlOf(t, db).Begin()
		require.NoError(t, err)
		_, err = tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, ref)
		require.NoError(t, err)
		_, err = tx.Exec(erasure.LedgerInsertSQL, ref)
		require.NoError(t, err)
		d, build := placeOrder(customer)
		done := make(chan error, 1)
		go func() {
			_, err := repo.SaveDecomposition(ctx, d, build)
			done <- err
		}()
		assert.True(t, blocked(done), "the write waits for the customer's lock")
		require.NoError(t, tx.Commit())
		require.NoError(t, <-done)
		assert.Zero(t, count(t, db, `SELECT count(*) FROM decompositions WHERE customer_id = ?`, customer))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM decompositions WHERE order_id = ? AND customer_id LIKE 'erased-%'`, d.OrderID))
	})

	t.Run("an erase waits for a write that is committing and then anonymises it", func(t *testing.T) {
		customer := uuid.NewString()
		ref := testKeys(t).CustomerRef(customer)
		tx, err := sqlOf(t, db).Begin()
		require.NoError(t, err)
		_, err = tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, ref)
		require.NoError(t, err)
		d, _ := placeOrder(customer)
		_, err = tx.Exec(`INSERT INTO decompositions (id, order_id, saga_id, customer_id, service_order) VALUES ($1, $2, 's', $3, '{"customerId":"`+customer+`"}')`, d.ID, d.OrderID, customer)
		require.NoError(t, err)
		done := make(chan error, 1)
		go func() { done <- newEraser(t, db).EraseCustomer(ctx, customer) }()
		assert.True(t, blocked(done), "the erase waits for the customer's lock")
		require.NoError(t, tx.Commit())
		require.NoError(t, <-done)
		assert.Zero(t, count(t, db, `SELECT count(*) FROM decompositions WHERE customer_id = ?`, customer))
	})
}

// The SQL that strips the place id copes with a service order whose items are not the usual shape.
func TestEraseCustomer_OddServiceOrdersAreAnonymisedAsFarAsTheyGo(t *testing.T) {
	db := setupDB(t)
	customer := uuid.NewString()
	ids := map[string]string{
		"no items array":                    `{"customerId":"` + customer + `","serviceOrderItem":"none"}`,
		"item without characteristics":      `{"customerId":"` + customer + `","serviceOrderItem":[{"id":"1"},"scalar",{"service":{"serviceCharacteristic":"x"}}]}`,
		"characteristic without a name":     `{"customerId":"` + customer + `","serviceOrderItem":[{"service":{"serviceCharacteristic":[{"value":"v"},{"name":"SiteID","value":"p"}]}}]}`,
		"items in order, SiteID everywhere": `{"customerId":"` + customer + `","serviceOrderItem":[{"id":"a","service":{"serviceCharacteristic":[{"name":"SiteID","value":"p"}]}},{"id":"b","service":{"serviceCharacteristic":[{"name":"SiteID","value":"q"},{"name":"QoS","value":"BE"}]}}]}`,
	}
	orders := map[string]string{}
	for name, so := range ids {
		id, order := uuid.NewString(), uuid.NewString()
		require.NoError(t, db.Exec(`INSERT INTO decompositions (id, order_id, saga_id, customer_id, service_order) VALUES (?, ?, 's', ?, ?::jsonb)`, id, order, customer, so).Error)
		orders[name] = order
	}

	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))

	get := func(name string) string {
		var so string
		require.NoError(t, db.Raw(`SELECT service_order::text FROM decompositions WHERE order_id = ?`, orders[name]).Scan(&so).Error)
		return so
	}
	for name := range ids {
		assert.NotContains(t, get(name), customer, name)
		assert.NotContains(t, get(name), `"p"`, name)
		assert.NotContains(t, get(name), `"q"`, name)
	}
	assert.Contains(t, get("no items array"), `"none"`)
	assert.Contains(t, get("item without characteristics"), `"scalar"`)
	assert.Contains(t, get("characteristic without a name"), `"v"`)
	items := get("items in order, SiteID everywhere")
	assert.Less(t, strings.Index(items, `"a"`), strings.Index(items, `"b"`), "the items keep their order")
	assert.Contains(t, items, `"QoS"`)
}

// The erasure migrations are the kit's templates, rendered once and committed, with the lock
// timeout every migration sets: a template change in pkg/erasure that is not regenerated here
// would leave this service on the old SQL.
func TestErasureMigrations_AreTheKitsTemplatesRendered(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile("../../infrastructure/postgres/migrations/" + name)
		require.NoError(t, err)
		return string(b)
	}
	const lock = "SET LOCAL lock_timeout = '5s';\n\n"
	up, down := erasure.LedgerMigration()
	assert.Equal(t, lock+up, read("000006_erased_customers.up.sql"))
	assert.Equal(t, "-- LOSSY: drops the tombstone ledger, so a late order of an erased customer would be decomposed under the customer's id; the ledger is rebuilt only by running the erase again.\n"+lock+down,
		read("000006_erased_customers.down.sql"))

	auditUp, auditDown, err := erasure.AuditRedactMigration(erasure.AuditRedactConfig{
		AppRole: "current_user", PseudonymiseActor: true,
		Tables: []erasure.AuditTable{{Name: "decompositions", Keep: []string{"id", "order_id", "saga_id", "created_at", "updated_at"}}},
	})
	require.NoError(t, err)
	assert.Equal(t, lock+auditUp, read("000007_audit_redact.up.sql"))
	assert.Equal(t, lock+auditDown, read("000007_audit_redact.down.sql"))
}

func TestMigrations000006And000007_DownThenUpRoundTrip(t *testing.T) {
	db := setupDB(t)
	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", strings.TrimSpace(dbURL))
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	t.Cleanup(func() { _ = m.Up() })
	require.NoError(t, m.Migrate(5), "000007 and 000006 down")
	assert.Zero(t, count(t, db, `SELECT count(*) FROM pg_proc WHERE proname = 'redact_subject'`))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM information_schema.tables WHERE table_name = 'erased_customers'`))
	require.NoError(t, m.Up(), "000006 and 000007 up again")
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM information_schema.tables WHERE table_name = 'erased_customers'`))
}

// DEAD is the status the kit's scrub moves a pending row to, and the relay never claims it.
func TestOutboxStatusDead_IsTheKitsTerminalStatus(t *testing.T) {
	assert.Equal(t, erasure.TerminalOutboxStatus, domain.OutboxStatusDead)
	assert.Equal(t, "order-decomposition", repository.ServiceName)
}
