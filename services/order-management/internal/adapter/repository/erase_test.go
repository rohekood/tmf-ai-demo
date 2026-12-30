package repository_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/order-management/internal/adapter/repository"
	"tmf/services/order-management/internal/core/domain"
	"tmf/services/order-management/internal/core/ports"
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

// failRow fails every statement that reads rows back (Raw(...).Scan) and touches needle.
func failRow(t *testing.T, db *gorm.DB, needle string) {
	t.Helper()
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register("fail:row:"+needle, func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), needle) {
			_ = tx.AddError(errInjected)
		}
	}))
}

func newEraser(t *testing.T, db *gorm.DB) *repository.Eraser {
	t.Helper()
	return repository.NewEraser(db, testKeys(t), retention)
}

// An order of customer with a cart that carries the place, a note and the product configuration.
func personalOrder(customer string) domain.ProductOrder {
	saga := uuid.NewString()
	return domain.NewOrder(domain.CreateCommand{
		SagaID: saga, CartID: "cart-" + saga, CustomerID: customer,
		Cart: []byte(`{"id":"cart-` + saga + `","customerId":"` + customer + `","status":"Closed","totalPriceAmount":49.9,"totalPriceCurrency":"EUR",` +
			`"note":"leave it at the back door","address":{"street":"Main Street 1"},` +
			`"items":[{"id":"i1","offeringId":"o1","quantity":2,"unitAmount":24.95,"currency":"EUR","productConfig":{"placeId":"geo-9"}}]}`),
	}, t0)
}

func orderEvent(o domain.ProductOrder) domain.OutboxEvent {
	payload, _ := json.Marshal(map[string]string{"sagaId": o.SagaID, "orderId": o.ID, "customerId": o.CustomerID})
	return domain.OutboxEvent{ID: uuid.NewString(), Topic: rabbitmq.EvtOrderManagementCreated, Payload: payload, Status: domain.OutboxStatusPending, CreatedAt: time.Now().UTC()}
}

type storedRow struct {
	CustomerID       string
	Cart             string
	FulfilmentReason *string
}

func readOrder(t *testing.T, db *gorm.DB, id string) storedRow {
	t.Helper()
	var r storedRow
	require.NoError(t, db.Raw(`SELECT customer_id, cart::text AS cart, fulfilment_reason FROM product_orders WHERE id = ?`, id).Scan(&r).Error)
	return r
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

// seeded stores two orders of the customer (one with a fulfilment failure reason and a published
// reply that carries the acting user) and one of another customer.
func seeded(t *testing.T, db *gorm.DB, repo ports.Repository, customer string) (mine []domain.ProductOrder, other domain.ProductOrder) {
	t.Helper()
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "auth0|"+customer)
	for range 2 {
		o := personalOrder(customer)
		_, err := repo.CreateOrder(ctx, o, orderEvent)
		require.NoError(t, err)
		mine = append(mine, o)
	}
	require.NoError(t, db.Exec(`UPDATE product_orders SET fulfilment_service_order_id = gen_random_uuid(), fulfilment_state = 'failed',
		fulfilment_reason = 'no capacity at Main Street 1', fulfilment_at = now() WHERE id = ?`, mine[0].ID).Error)
	require.NoError(t, db.Exec(`UPDATE outbox_events SET status = 'PUBLISHED' WHERE payload->>'sagaId' = ?`, mine[1].SagaID).Error)
	other = personalOrder("other-" + uuid.NewString())
	_, err := repo.CreateOrder(ctx, other, orderEvent)
	require.NoError(t, err)
	return mine, other
}

func TestEraseCustomer_AnonymisesTheOrdersRedactsTheAuditScrubsTheOutboxAndConfirms(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, repository.WithErasureKeys(testKeys(t)))
	customer := "cust-" + uuid.NewString()
	mine, other := seeded(t, db, repo, customer)
	otherBefore := readOrder(t, db, other.ID)

	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))

	// The orders stay, under one tombstone id of this run; items and totals stay, the rest is gone.
	a, b := readOrder(t, db, mine[0].ID), readOrder(t, db, mine[1].ID)
	assert.True(t, erasure.IsTombstoneID(a.CustomerID), a.CustomerID)
	assert.Equal(t, a.CustomerID, b.CustomerID)
	for _, r := range []storedRow{a, b} {
		for _, gone := range []string{customer, "back door", "Main Street", "geo-9", "productConfig"} {
			assert.NotContains(t, r.Cart, gone)
		}
		assert.Contains(t, r.Cart, `"offeringId": "o1"`)
		assert.Contains(t, r.Cart, `"totalPriceAmount": 49.9`)
	}
	assert.Nil(t, a.FulfilmentReason)
	var state string
	require.NoError(t, db.Raw(`SELECT fulfilment_state FROM product_orders WHERE id = ?`, mine[0].ID).Scan(&state).Error)
	assert.Equal(t, "failed", state, "the fulfilment itself is not personal and stays")
	assert.Equal(t, otherBefore, readOrder(t, db, other.ID), "another customer's order is untouched")

	// No audit copy of the customer is left, and the trail of who did what is.
	var leaked int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE table_name = 'product_orders'
		AND coalesce(new_data, original_data)->>'id' IN (?, ?)
		AND (original_data::text LIKE ? OR new_data::text LIKE ? OR original_data::text LIKE '%Main Street%' OR new_data::text LIKE '%Main Street%'
		     OR original_data::text LIKE '%no capacity%' OR new_data::text LIKE '%no capacity%')`,
		mine[0].ID, mine[1].ID, "%"+customer+"%", "%"+customer+"%").Scan(&leaked).Error)
	assert.Zero(t, leaked)
	var redacted int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE table_name = 'product_orders'
		AND coalesce(new_data, original_data)->>'id' = ? AND coalesce(new_data, original_data)->>'redacted' = 'true' AND query IS NULL AND user_name = ?`,
		mine[0].ID, "auth0|"+customer).Scan(&redacted).Error)
	assert.Positive(t, redacted)

	// The outbox rows that name the customer lose their payload and headers; a pending one is never relayed.
	var rows []repository.OutboxTable
	require.NoError(t, db.Where("payload->>'redacted' = 'true' AND topic = ?", rabbitmq.EvtOrderManagementCreated).Find(&rows).Error)
	for _, r := range rows {
		assert.Nil(t, r.Headers)
	}
	var pending int64
	require.NoError(t, db.Model(&repository.OutboxTable{}).Where("status = 'PENDING' AND payload->>'customerId' = ?", customer).Count(&pending).Error)
	assert.Zero(t, pending)
	var dead, published int64
	require.NoError(t, db.Model(&repository.OutboxTable{}).Where("status = 'DEAD' AND payload->>'redacted' = 'true'").Count(&dead).Error)
	require.NoError(t, db.Model(&repository.OutboxTable{}).Where("status = 'PUBLISHED' AND payload->>'redacted' = 'true'").Count(&published).Error)
	assert.NotZero(t, dead)
	assert.NotZero(t, published)
	var otherPayload string
	require.NoError(t, db.Raw(`SELECT payload::text FROM outbox_events WHERE payload->>'sagaId' = ?`, other.SagaID).Scan(&otherPayload).Error)
	assert.Contains(t, otherPayload, other.CustomerID)

	// The tombstone and the confirmation, which carry the HMAC and never the id.
	ref := testKeys(t).CustomerRef(customer)
	var ledger bool
	require.NoError(t, db.Raw(erasure.LedgerCheckSQL, ref).Scan(&ledger).Error)
	assert.True(t, ledger)
	got := confirmations(t, db, ref)
	require.Len(t, got, 1)
	assert.Equal(t, "order-management", got[0].Service)
	assert.Equal(t, erasure.OutcomeErased, got[0].Outcome)
	assert.EqualValues(t, 2, got[0].Counts["product_orders"])
	assert.Positive(t, got[0].Counts["audit.logged_actions"])
	assert.Positive(t, got[0].Counts["outbox_events"])
	var raw string
	require.NoError(t, db.Raw(`SELECT payload::text FROM outbox_events WHERE topic = ? AND payload->>'customerRef' = ?`, erasure.ConfirmationRoutingKey, ref).Scan(&raw).Error)
	assert.NotContains(t, raw, customer)
	var status string
	require.NoError(t, db.Raw(`SELECT status FROM outbox_events WHERE topic = ? AND payload->>'customerRef' = ?`, erasure.ConfirmationRoutingKey, ref).Scan(&status).Error)
	assert.Equal(t, domain.OutboxStatusPending, status, "the relay publishes it")
}

func TestEraseCustomer_ASecondDeliveryChangesNothingAndConfirmsAgain(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, repository.WithErasureKeys(testKeys(t)))
	customer := "cust-" + uuid.NewString()
	mine, _ := seeded(t, db, repo, customer)
	eraser := newEraser(t, db)
	require.NoError(t, eraser.EraseCustomer(context.Background(), customer))
	first := readOrder(t, db, mine[0].ID)

	require.NoError(t, eraser.EraseCustomer(context.Background(), customer))

	assert.Equal(t, first, readOrder(t, db, mine[0].ID), "no second tombstone id")
	got := confirmations(t, db, testKeys(t).CustomerRef(customer))
	require.Len(t, got, 2)
	assert.Equal(t, erasure.OutcomeErased, got[0].Outcome)
	assert.Equal(t, erasure.OutcomeNothingFound, got[1].Outcome)
	var n int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys(t).CustomerRef(customer)).Scan(&n).Error)
	assert.EqualValues(t, 1, n)
}

func TestEraseCustomer_AnUnknownCustomerIsNothingFoundAndStillWritesTheTombstone(t *testing.T) {
	db := setupDB(t)
	customer := "never-ordered-" + uuid.NewString()

	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))

	got := confirmations(t, db, testKeys(t).CustomerRef(customer))
	require.Len(t, got, 1)
	assert.Equal(t, erasure.OutcomeNothingFound, got[0].Outcome)
	var ledger bool
	require.NoError(t, db.Raw(erasure.LedgerCheckSQL, testKeys(t).CustomerRef(customer)).Scan(&ledger).Error)
	assert.True(t, ledger)
}

func TestEraseCustomer_FailureLeavesTheCustomerWhole(t *testing.T) {
	for _, tc := range []struct {
		name, kind, needle string
	}{
		{"user setting", "raw", "set_config"},
		{"customer lock", "raw", "pg_advisory_xact_lock"},
		{"orders read", "query", "product_orders"},
		{"order update", "update", "product_orders"},
		{"audit redaction", "row", "audit.redact_subject"},
		{"headers", "raw", "SET headers"},
		{"outbox scrub", "raw", "redacted"},
		{"tombstone", "raw", "INSERT INTO erased_customers"},
		{"confirmation", "create", "outbox_events"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupDB(t)
			repo := repository.NewRepository(db, repository.WithErasureKeys(testKeys(t)))
			customer := "cust-" + uuid.NewString()
			mine, _ := seeded(t, db, repo, customer)
			if tc.kind == "row" {
				failRow(t, db, tc.needle)
			} else {
				failWhen(t, db, tc.kind, tc.needle)
			}

			err := newEraser(t, db).EraseCustomer(context.Background(), customer)

			require.ErrorIs(t, err, errInjected)
			clean, err := gorm.Open(gormPostgres.Open(strings.TrimSpace(dbURL)), &gorm.Config{})
			require.NoError(t, err)
			sqlDB, err := clean.DB()
			require.NoError(t, err)
			defer func() { _ = sqlDB.Close() }()
			assert.Equal(t, customer, readOrder(t, clean, mine[0].ID).CustomerID, "rolled back")
			assert.Empty(t, confirmations(t, clean, testKeys(t).CustomerRef(customer)))
			var ledger bool
			require.NoError(t, clean.Raw(erasure.LedgerCheckSQL, testKeys(t).CustomerRef(customer)).Scan(&ledger).Error)
			assert.False(t, ledger)
		})
	}
}

// A create that arrives after the erase (the saga was still running) keeps the order, as a legal
// record, under a tombstone id of its own and without the personal part of the cart.
func TestCreateOrder_AfterTheEraseStoresATombstonedAnonymisedOrder(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, repository.WithErasureKeys(testKeys(t)))
	customer := "cust-" + uuid.NewString()
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))
	late := personalOrder(customer)

	got, err := repo.CreateOrder(context.Background(), late, orderEvent)

	require.NoError(t, err)
	assert.True(t, erasure.IsTombstoneID(got.CustomerID), got.CustomerID)
	stored := readOrder(t, db, late.ID)
	assert.Equal(t, got.CustomerID, stored.CustomerID)
	for _, gone := range []string{customer, "back door", "Main Street", "geo-9"} {
		assert.NotContains(t, stored.Cart, gone)
	}
	assert.Contains(t, stored.Cart, `"offeringId": "o1"`)
	var payload string
	require.NoError(t, db.Raw(`SELECT payload::text FROM outbox_events WHERE payload->>'sagaId' = ?`, late.SagaID).Scan(&payload).Error)
	assert.NotContains(t, payload, customer, "the reply names the tombstone")
	assert.Contains(t, payload, got.CustomerID)
}

func TestCreateOrder_WithoutACustomerOrWithoutKeysChecksNoLedger(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, repository.WithErasureKeys(testKeys(t)))
	o := personalOrder("")
	got, err := repo.CreateOrder(context.Background(), o, orderEvent)
	require.NoError(t, err)
	assert.Empty(t, got.CustomerID)

	customer := "cust-" + uuid.NewString()
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))
	plain := repository.NewRepository(db)
	kept := personalOrder(customer)
	got, err = plain.CreateOrder(context.Background(), kept, orderEvent)
	require.NoError(t, err)
	assert.Equal(t, customer, got.CustomerID, "no keys: no ledger check")
}

func TestCreateTermination_AfterTheEraseIsRefusedAndStoresNothing(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, repository.WithErasureKeys(testKeys(t)))
	customer := "cust-" + uuid.NewString()
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))
	order := domain.NewTerminationOrder(domain.Termination{CustomerID: customer}, t0)

	err := repo.CreateTermination(context.Background(), order, nil, terminationEvent)

	require.ErrorIs(t, err, domain.ErrProductNotFound)
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM product_orders WHERE id = ?`, order.ID))
}

func TestCreateTermination_ALedgerFailureIsReported(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, repository.WithErasureKeys(testKeys(t)))
	failRow(t, db, "erased_customers")
	order := domain.NewTerminationOrder(domain.Termination{CustomerID: "cust-" + uuid.NewString()}, t0)

	err := repo.CreateTermination(context.Background(), order, nil, terminationEvent)

	require.ErrorIs(t, err, errInjected)
}

// An event that arrives after the erase does not give the anonymised order its free text back.
func TestRecordFulfilment_ForAnAnonymisedOrderDropsTheReason(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, repository.WithErasureKeys(testKeys(t)))
	customer := "cust-" + uuid.NewString()
	o := personalOrder(customer)
	_, err := repo.CreateOrder(context.Background(), o, orderEvent)
	require.NoError(t, err)
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))
	cmd := fulfilCmd(o, uuid.NewString(), "failed", t0)
	cmd.Reason = "no capacity at Main Street 1"

	result, err := repo.RecordFulfilment(context.Background(), cmd, t0, fulfilChanged)

	require.NoError(t, err)
	assert.Equal(t, domain.FulfilmentApplied, result)
	stored, err := repo.GetOrder(context.Background(), o.ID)
	require.NoError(t, err)
	assert.Empty(t, stored.Fulfilment.Reason)
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM outbox_events WHERE payload::text LIKE '%Main Street%'`))
}

// An erase and a create of the same customer take turns, so the order that commits second sees the
// other: no order under the real id survives the erase.
func TestEraseCustomer_ConcurrentCreatesNeverLeaveAnOrderUnderTheRealId(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, repository.WithErasureKeys(testKeys(t)))
	customer := "cust-" + uuid.NewString()
	eraser := newEraser(t, db)
	done := make(chan error, 9)
	for range 8 {
		go func() {
			_, err := repo.CreateOrder(context.Background(), personalOrder(customer), orderEvent)
			done <- err
		}()
	}
	go func() { done <- eraser.EraseCustomer(context.Background(), customer) }()
	for range 9 {
		require.NoError(t, <-done)
	}

	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM product_orders WHERE customer_id = ?`, customer))
}

// A blank id cannot be confirmed (the consumer wrapper never passes one): the erase is refused whole.
func TestEraseCustomer_ABlankIdIsRefusedAndChangesNothing(t *testing.T) {
	db := setupDB(t)

	err := newEraser(t, db).EraseCustomer(context.Background(), " ")

	require.ErrorIs(t, err, erasure.ErrInvalidCustomerID)
	var ledger bool
	require.NoError(t, db.Raw(erasure.LedgerCheckSQL, testKeys(t).CustomerRef(" ")).Scan(&ledger).Error)
	assert.False(t, ledger)
}

func TestCreateOrder_ALedgerLockFailureIsReportedAndStoresNothing(t *testing.T) {
	for _, needle := range []string{"pg_advisory_xact_lock", "erased_customers"} {
		t.Run(needle, func(t *testing.T) {
			db := setupDB(t)
			if needle == "erased_customers" {
				failRow(t, db, needle)
			} else {
				failWhen(t, db, "raw", needle)
			}
			repo := repository.NewRepository(db, repository.WithErasureKeys(testKeys(t)))
			order := personalOrder("cust-" + uuid.NewString())

			_, err := repo.CreateOrder(context.Background(), order, orderEvent)

			require.ErrorIs(t, err, errInjected)
			assert.Contains(t, err.Error(), "db create order failed")
			assert.Zero(t, countOf(t, db, `SELECT count(*) FROM product_orders WHERE id = ?`, order.ID))
		})
	}
}

// A write that arrives after the erase for an erased customer's order carries the customer as the
// acting user (the message was propagated from the customer's session). The record is kept, but
// neither the outbox row's headers nor the audit row name that user: no later erase delivery would
// scrub them, because the payload names only the tombstone (PERSONAL_DATA.md s.4.5.3 and s.4.8).
func TestLateWrites_NeitherTheOutboxHeadersNorTheAuditUserNameTheErasedCustomer(t *testing.T) {
	type lateCase struct {
		name string
		// prepare stores what the late write acts on, before the erase, and returns the order's id
		// and saga (for a late create: the ones it will have) and the write itself.
		prepare func(t *testing.T, repo ports.Repository, customer string) (id, saga string, late func(ctx context.Context) error)
	}
	prepared := func(t *testing.T, repo ports.Repository, o domain.ProductOrder) domain.ProductOrder {
		t.Helper()
		_, err := repo.CreateOrder(context.Background(), o, orderEvent)
		require.NoError(t, err)
		return o
	}
	cases := []lateCase{
		{"create", func(t *testing.T, repo ports.Repository, customer string) (string, string, func(context.Context) error) {
			o := personalOrder(customer)
			return o.ID, o.SagaID, func(ctx context.Context) error { _, err := repo.CreateOrder(ctx, o, orderEvent); return err }
		}},
		{"hold review", func(t *testing.T, repo ports.Repository, customer string) (string, string, func(context.Context) error) {
			base := personalOrder(customer)
			o := domain.NewHeldOrder(domain.HoldCommand{CreateCommand: domain.CreateCommand{
				SagaID: base.SagaID, CartID: base.CartID, CustomerID: customer, Cart: base.Cart,
			}}, t0)
			prepared(t, repo, o)
			return o.ID, o.SagaID, func(ctx context.Context) error {
				return repo.ReviewOrder(ctx, o.ID, domain.DecisionApproved, t0.Add(time.Hour), reviewEvent)
			}
		}},
		{"fulfilment", func(t *testing.T, repo ports.Repository, customer string) (string, string, func(context.Context) error) {
			o := prepared(t, repo, personalOrder(customer))
			return o.ID, o.SagaID, func(ctx context.Context) error {
				_, err := repo.RecordFulfilment(ctx, fulfilCmd(o, uuid.NewString(), "inProgress", t0), t0, fulfilChanged)
				return err
			}
		}},
		{"installation", func(t *testing.T, repo ports.Repository, customer string) (string, string, func(context.Context) error) {
			o := prepared(t, repo, personalOrder(customer))
			return o.ID, o.SagaID, func(ctx context.Context) error {
				_, _, err := repo.RecordInstallation(ctx, installCmd(o, uuid.NewString(), t0), t0, installed)
				return err
			}
		}},
		{"completion", func(t *testing.T, repo ports.Repository, customer string) (string, string, func(context.Context) error) {
			o := prepared(t, repo, personalOrder(customer))
			return o.ID, o.SagaID, func(ctx context.Context) error {
				_, err := repo.CompleteOrder(ctx, o.ID, t0, completedEvent(o.SagaID, o.ID))
				return err
			}
		}},
		{"compensating cancel", func(t *testing.T, repo ports.Repository, customer string) (string, string, func(context.Context) error) {
			o := prepared(t, repo, personalOrder(customer))
			return o.ID, o.SagaID, func(ctx context.Context) error {
				return repo.CancelOrder(ctx, o.ID, t0, cancelEvent(o.SagaID, o.ID))
			}
		}},
		{"customer cancel", func(t *testing.T, repo ports.Repository, customer string) (string, string, func(context.Context) error) {
			o := prepared(t, repo, personalOrder(customer))
			_, err := repo.CompleteOrder(context.Background(), o.ID, t0, completedEvent(o.SagaID, o.ID))
			require.NoError(t, err)
			return o.ID, o.SagaID, func(ctx context.Context) error {
				_, err := repo.RequestCancel(ctx, o.ID, t0.Add(time.Hour), requestCancelEvent)
				return err
			}
		}},
	}
	for _, tc := range cases {
		// The switch to the system user is the second set_config of the transaction (the first is the
		// acting user's): when it fails the write fails and stores nothing.
		t.Run(tc.name+" fails when the audit identity cannot be switched", func(t *testing.T) {
			db := setupDB(t)
			repo := repository.NewRepository(db, repository.WithErasureKeys(testKeys(t)))
			customer := "cust-alice-" + uuid.NewString()
			_, saga, late := tc.prepare(t, repo, customer)
			require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))
			var calls atomic.Int32
			require.NoError(t, db.Callback().Raw().Before("gorm:raw").Register("fail:second:set_config", func(tx *gorm.DB) {
				if strings.Contains(tx.Statement.SQL.String(), "set_config") && calls.Add(1) == 2 {
					_ = tx.AddError(errInjected)
				}
			}))

			require.ErrorIs(t, late(context.Background()), errInjected)

			if tc.name == "create" {
				assert.Zero(t, countOf(t, db, `SELECT count(*) FROM product_orders WHERE saga_id = ?`, saga), "nothing stored")
			}
		})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := setupDB(t)
			repo := repository.NewRepository(db, repository.WithErasureKeys(testKeys(t)))
			customer := "cust-alice-" + uuid.NewString()
			corr := "corr-" + uuid.NewString()
			id, saga, late := tc.prepare(t, repo, customer)
			require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))
			ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, customer)
			ctx = context.WithValue(ctx, rabbitmq.ContextKeyUser, customer)
			ctx = context.WithValue(ctx, rabbitmq.ContextKeyCorrelationID, corr)

			require.NoError(t, late(ctx))

			var headers []string
			require.NoError(t, db.Raw(`SELECT headers::text FROM outbox_events WHERE payload->>'sagaId' = ? AND headers IS NOT NULL`, saga).Scan(&headers).Error)
			require.NotEmpty(t, headers, "the late write queued a row")
			for _, h := range headers {
				assert.JSONEq(t, `{"X-Correlation-ID":"`+corr+`"}`, h, "no user, the correlation id stays")
			}
			assert.Zero(t, countOf(t, db, `SELECT count(*) FROM outbox_events WHERE headers::text LIKE '%' || ? || '%'`, customer))
			assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, customer), "no audit row names the customer")
			assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = 'system.order-management' AND new_data->>'id' = ?`, id))
		})
	}
}

// The customer link a compensating cancel reads before its first write decides the audit identity: a
// failed read fails the cancel.
func TestCancelOrder_AFailedCustomerLookupIsReported(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, repository.WithErasureKeys(testKeys(t)))
	o := personalOrder("cust-" + uuid.NewString())
	_, err := repo.CreateOrder(context.Background(), o, orderEvent)
	require.NoError(t, err)
	// The lookup scans a column, which runs as a row read; the table is known before the SQL is built.
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register("fail:row:customer_id", func(tx *gorm.DB) {
		if tx.Statement.Table == "product_orders" {
			_ = tx.AddError(errInjected)
		}
	}))

	err = repo.CancelOrder(context.Background(), o.ID, t0, cancelEvent(o.SagaID, o.ID))

	require.ErrorIs(t, err, errInjected)
}

// The erase is a write of the system whoever asks for it: a self-service deletion carries the
// customer's own id (not an auth0 subject), which must not name the erase's own rows, so an erase run
// as the context user would leave the id in the rows it writes itself.
func TestEraseCustomer_RunsAsTheSystemWhoeverIsInTheContext(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, repository.WithErasureKeys(testKeys(t)))
	customer := "cust-alice-" + uuid.NewString()
	mine, _ := seeded(t, db, repo, customer)
	before := countOf(t, db, `SELECT count(*) FROM audit.logged_actions`)
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, customer)
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyUser, customer)
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyCorrelationID, "corr-erase")

	require.NoError(t, newEraser(t, db).EraseCustomer(ctx, customer))

	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, customer), "no audit row names the customer")
	assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = 'system.order-management' AND new_data->>'id' = ?`, mine[0].ID),
		"the erase's own update is the system's")
	assert.Greater(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions`), before)
	// The seeded rows of the other customer carry "auth0|<id>", so the id is matched as a whole value.
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM outbox_events WHERE headers::text LIKE '%"' || ? || '"%'`, customer), "no outbox header names the customer")
	var conf []string
	require.NoError(t, db.Raw(`SELECT headers::text FROM outbox_events WHERE topic = ? AND payload->>'customerRef' = ?`, erasure.ConfirmationRoutingKey, testKeys(t).CustomerRef(customer)).Scan(&conf).Error)
	require.NotEmpty(t, conf)
	for _, h := range conf {
		assert.JSONEq(t, `{"X-Correlation-ID":"corr-erase"}`, h, "the confirmation carries the correlation id and no user")
	}
}

// A cancel that races an erase waits for the erase's row lock and then sees the tombstone, so it is
// a write of the system: neither its audit row nor its outbox headers name the customer.
func TestCancelOrder_RacingAnEraseIsAWriteOfTheSystem(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, repository.WithErasureKeys(testKeys(t)))
	customer := "cust-alice-" + uuid.NewString()
	o := personalOrder(customer)
	_, err := repo.CreateOrder(context.Background(), o, orderEvent)
	require.NoError(t, err)

	// The erase's step, held open: the order is anonymised and locked, not yet committed.
	erase := db.Begin()
	require.NoError(t, erase.Error)
	require.NoError(t, erase.Exec(`UPDATE product_orders SET customer_id = ? WHERE id = ?`, erasure.NewTombstoneID(), o.ID).Error)

	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, customer)
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyUser, customer)
	done := make(chan error, 1)
	go func() { done <- repo.CancelOrder(ctx, o.ID, t0, cancelEvent(o.SagaID, o.ID)) }()
	require.Eventually(t, func() bool {
		return countOf(t, db, `SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE '%product_orders%FOR UPDATE%'`) > 0
	}, 10*time.Second, 20*time.Millisecond, "the cancel waits for the erase")
	require.NoError(t, erase.Commit().Error)
	require.NoError(t, <-done)

	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, customer))
	assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = 'system.order-management' AND new_data->>'id' = ? AND new_data->>'state' = 'cancelled'`, o.ID))
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM outbox_events WHERE headers::text LIKE '%' || ? || '%'`, customer))
}

// The erase pseudonymises the audit user_name of the customer's own self-service writes
// (PERSONAL_DATA.md 4.8, owner decision 2026-12-29): the customer's pre-erase row gets the tombstone
// id, a staff name stays. The near-miss actor differs only in case and sits on a row that is found
// by its data: it is a different user, so its name stays (an exact match, not lower()).
func TestEraseCustomer_PseudonymisesTheCustomersOwnAuditUserNameAndKeepsOthers(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, repository.WithErasureKeys(testKeys(t)))
	customer := "cust-" + uuid.NewString()
	nearMiss := strings.ToUpper(customer)
	require.NotEqual(t, customer, nearMiss)

	actors := map[string]string{} // order id -> the user the write was made as
	for _, actor := range []string{customer, "staff.bob", nearMiss} {
		o := personalOrder(customer)
		ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, actor)
		_, err := repo.CreateOrder(ctx, o, orderEvent)
		require.NoError(t, err)
		actors[actor] = o.ID
	}
	userName := func(id string) string {
		var u string
		require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'product_orders' AND action = 'I' AND new_data->>'id' = ?`, id).Scan(&u).Error)
		return u
	}
	require.Equal(t, customer, userName(actors[customer]), "the fixture wrote the row as the customer")

	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))

	tombstone := readOrder(t, db, actors[customer]).CustomerID
	require.True(t, erasure.IsTombstoneID(tombstone), tombstone)
	assert.Equal(t, tombstone, userName(actors[customer]), "the customer's own write names the tombstone")
	assert.Equal(t, "staff.bob", userName(actors["staff.bob"]), "staff on the customer's order stays")
	assert.Equal(t, nearMiss, userName(actors[nearMiss]), "a name that differs in case is another user")
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, customer))
}

// The actor is canonicalised when recorded (audituser.FromContext): a uuid customer id that reached the
// service in upper case, braced or unhyphenated is audited lower case and hyphenated, so the erase's
// exact audit.user_name match pseudonymises it; a non-uuid actor is recorded as given.
func TestAuditActor_AUuidCustomerInAnyFormIsPseudonymisedOnErase(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, repository.WithErasureKeys(testKeys(t)))
	customer := uuid.NewString()
	for name, actor := range map[string]string{
		"upper case": strings.ToUpper(customer), "braced": "{" + customer + "}", "unhyphenated": strings.ReplaceAll(customer, "-", ""),
	} {
		o := personalOrder(customer)
		ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, actor)
		_, err := repo.CreateOrder(ctx, o, orderEvent)
		require.NoError(t, err, name)
		var u string
		require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'product_orders' AND action = 'I' AND new_data->>'id' = ?`, o.ID).Scan(&u).Error)
		assert.Equal(t, customer, u, name)
	}
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, customer))
}
