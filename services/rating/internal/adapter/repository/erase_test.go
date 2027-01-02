package repository_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/rating/internal/adapter/repository"
	"tmf/services/rating/internal/core/domain"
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

var errInjected = errors.New("injected failure")

// failWhen makes every statement of the kind that touches needle (in its SQL or as its table) fail.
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
	case "raw":
		err = db.Callback().Raw().Before("gorm:raw").Register("fail:raw:"+needle, fn)
	case "row": // Raw(...).Scan: statements that read a row back
		err = db.Callback().Row().Before("gorm:row").Register("fail:row:"+needle, fn)
	default:
		t.Fatalf("unknown kind %q", kind)
	}
	require.NoError(t, err)
}

// newDBWithURL returns a migrated database and its URL, so a test can open a second, clean
// connection to read what a failed transaction left.
func newDBWithURL(t *testing.T) (*gorm.DB, string) {
	t.Helper()
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	return openDB(t, url), url
}

func newEraser(t *testing.T, db *gorm.DB) *repository.Eraser {
	t.Helper()
	return repository.NewEraser(db, testKeys(t), retention)
}

func newKeyedRepo(t *testing.T, db *gorm.DB) *repository.Repo {
	t.Helper()
	return repository.NewRepo(db, repository.WithErasureKeys(testKeys(t)))
}

func countOf(t *testing.T, db *gorm.DB, query string, args ...any) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Raw(query, args...).Scan(&n).Error)
	return n
}

func chargeFor(customer, orderID, item, typ string) domain.Charge {
	c := charge(orderID, item, typ)
	c.CustomerID = customer
	return c
}

func usageChargeFor(customer string) domain.Charge {
	c := usageCharge(uuid.NewString())
	c.CustomerID = customer
	return c
}

// chargeEvent is the payload of evt.billing.charge.created as the publisher writes it: the billing
// account is the customer id.
func chargeEvent(customer string) string {
	b, _ := json.Marshal(map[string]any{"appliedCustomerBillingRate": map[string]any{
		"id": uuid.NewString(), "billingAccount": map[string]string{"id": customer, "@referredType": "BillingAccount"},
	}})
	return string(b)
}

func insertOutbox(t *testing.T, db *gorm.DB, status, payload, headers string, age time.Duration) string {
	t.Helper()
	id := uuid.NewString()
	var h any
	if headers != "" {
		h = headers
	}
	require.NoError(t, db.Exec(`INSERT INTO outbox_events (id, routing_key, payload, headers, status, created_at)
		VALUES (?, 'evt.billing.charge.created', ?::jsonb, ?::jsonb, ?, now() - ?::interval)`,
		id, payload, h, status, erasure.IntervalArg(age)).Error)
	return id
}

type outboxRow struct {
	Status  string
	Payload string
	Headers *string
}

func readOutbox(t *testing.T, db *gorm.DB, id string) outboxRow {
	t.Helper()
	var r outboxRow
	require.NoError(t, db.Raw(`SELECT status, payload::text AS payload, headers::text AS headers FROM outbox_events WHERE id = ?`, id).Scan(&r).Error)
	return r
}

func confirmations(t *testing.T, db *gorm.DB, ref string) []erasure.Confirmation {
	t.Helper()
	var rows []repository.OutboxEventModel
	require.NoError(t, db.Where("routing_key = ? AND payload->>'customerRef' = ?", erasure.ConfirmationRoutingKey, ref).
		Order("created_at, id").Find(&rows).Error)
	var out []erasure.Confirmation
	for _, r := range rows {
		assert.Nil(t, r.Headers, "the confirmation carries no identity")
		assert.Equal(t, repository.StatusPending, r.Status, "the relay publishes it")
		var c erasure.Confirmation
		require.NoError(t, json.Unmarshal(r.Payload, &c))
		out = append(out, c)
	}
	return out
}

type storedCharge struct {
	CustomerID string
	OrderID    *string
	ItemKey    *string
	NetMinor   int64
	GrossMinor int64
	UsageID    *string
}

func readCharge(t *testing.T, db *gorm.DB, id string) storedCharge {
	t.Helper()
	var c storedCharge
	require.NoError(t, db.Raw(`SELECT customer_id, order_id::text AS order_id, item_key, net_minor, gross_minor, usage_id FROM charges WHERE id = ?`, id).Scan(&c).Error)
	return c
}

// seeded stores two order charges and a usage charge of the customer, written as the customer
// (the audit trigger records the acting user), and one order charge of another customer.
func seeded(t *testing.T, db *gorm.DB, customer string) (mine []domain.Charge, other domain.Charge) {
	t.Helper()
	repo := newKeyedRepo(t, db)
	asCustomer := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, customer)
	order := uuid.NewString()
	mine = []domain.Charge{chargeFor(customer, order, "i1", domain.TypeRecurring), chargeFor(customer, order, "i1", domain.TypeOneTime), usageChargeFor(customer)}
	require.NoError(t, repository.NewTransactionManager(db).Run(asCustomer, func(ctx context.Context) error {
		if _, err := repo.CreateCharges(ctx, mine[:2]); err != nil {
			return err
		}
		_, err := repo.CreateUsageCharge(ctx, mine[2])
		return err
	}))
	other = chargeFor("other-"+uuid.NewString(), uuid.NewString(), "i1", domain.TypeRecurring)
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		_, err := repo.CreateCharges(ctx, []domain.Charge{other})
		return err
	}))
	return mine, other
}

func TestEraseCustomer_AnonymisesTheChargesRedactsTheAuditScrubsTheOutboxAndConfirms(t *testing.T) {
	db := newDB(t)
	customer := "cust-" + uuid.NewString()
	mine, other := seeded(t, db, customer)
	otherBefore := readCharge(t, db, other.ID)
	otherCustomer := other.CustomerID

	pending := insertOutbox(t, db, "PENDING", chargeEvent(customer), `{"X-User-ID":"`+customer+`","X-Correlation-ID":"c-1"}`, time.Minute)
	failed := insertOutbox(t, db, "FAILED", chargeEvent(customer), "", time.Hour)
	dead := insertOutbox(t, db, "DEAD", chargeEvent(customer), "", time.Hour)
	recent := insertOutbox(t, db, "PUBLISHED", chargeEvent(customer), `{"X-User-ID":"staff"}`, time.Hour)
	old := insertOutbox(t, db, "PUBLISHED", chargeEvent(customer), "", 30*24*time.Hour)
	othersRow := insertOutbox(t, db, "PENDING", chargeEvent(otherCustomer), `{"X-User-ID":"`+otherCustomer+`"}`, time.Minute)
	actedAs := insertOutbox(t, db, "PENDING", chargeEvent(otherCustomer), `{"X-User-ID":"`+customer+`","X-Correlation-ID":"c-2"}`, time.Minute)

	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))

	// The charges stay, under one tombstone id of this run; amounts and order references stay.
	tomb := readCharge(t, db, mine[0].ID).CustomerID
	assert.True(t, erasure.IsTombstoneID(tomb), tomb)
	for _, c := range mine {
		got := readCharge(t, db, c.ID)
		assert.Equal(t, tomb, got.CustomerID)
		assert.Equal(t, c.Net, got.NetMinor)
		assert.Equal(t, c.Gross, got.GrossMinor)
	}
	kept := readCharge(t, db, mine[0].ID)
	require.NotNil(t, kept.OrderID)
	assert.Equal(t, mine[0].OrderID, *kept.OrderID, "the order reference stays")
	assert.Equal(t, otherBefore, readCharge(t, db, other.ID), "another customer's charge is untouched")

	// No audit copy names the customer, the rows are marked redacted and lose the statement text,
	// and the customer's own writes are attributed to the tombstone (the trail of who did what stays).
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE original_data::text LIKE ? OR new_data::text LIKE ?
		OR user_name = ? OR query LIKE ?`, "%"+customer+"%", "%"+customer+"%", customer, "%"+customer+"%"))
	assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'charges' AND user_name = ?
		AND coalesce(new_data, original_data)->>'redacted' = 'true' AND query IS NULL`, tomb))
	assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'charges'
		AND coalesce(new_data, original_data)->>'customer_id' = ? AND coalesce(new_data, original_data)->>'net_minor' IS NOT NULL`, tomb))
	assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = 'system.rating' AND table_name = 'charges' AND action = 'U'`),
		"the erase itself is a write of the system")
	assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE coalesce(new_data, original_data)->>'customer_id' = ?`, otherCustomer),
		"another customer's audit rows are untouched")

	// The outbox rows that name the customer lose their payload (a waiting one is never relayed)
	// and the stored acting user; older published history is the pruner's.
	for _, id := range []string{pending, failed, dead} {
		r := readOutbox(t, db, id)
		assert.JSONEq(t, `{"redacted": true}`, r.Payload)
		assert.Equal(t, "DEAD", r.Status)
		assert.Nil(t, r.Headers)
	}
	r := readOutbox(t, db, recent)
	assert.JSONEq(t, `{"redacted": true}`, r.Payload)
	assert.Equal(t, "PUBLISHED", r.Status)
	assert.Nil(t, r.Headers)
	assert.Contains(t, readOutbox(t, db, old).Payload, customer, "past the retention the pruner owns it")
	o := readOutbox(t, db, othersRow)
	assert.Equal(t, "PENDING", o.Status)
	assert.Contains(t, o.Payload, otherCustomer)
	require.NotNil(t, o.Headers)
	assert.Contains(t, *o.Headers, otherCustomer, "another customer's row keeps its headers")
	a := readOutbox(t, db, actedAs)
	assert.Equal(t, "PENDING", a.Status, "a row that only names the customer as the acting user keeps its payload")
	assert.Contains(t, a.Payload, otherCustomer)
	assert.Nil(t, a.Headers, "but the stored acting user goes")

	// The tombstone and the confirmation, which carry the HMAC and never the id.
	ref := testKeys(t).CustomerRef(customer)
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, ref))
	got := confirmations(t, db, ref)
	require.Len(t, got, 1)
	assert.Equal(t, "rating", got[0].Service)
	assert.Equal(t, erasure.OutcomeErased, got[0].Outcome)
	assert.EqualValues(t, 3, got[0].Counts["charges"])
	assert.Positive(t, got[0].Counts["audit.logged_actions"])
	assert.EqualValues(t, 4, got[0].Counts["outbox_events"], "the payloads of the pending, failed, dead and recent rows")
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM outbox_events WHERE routing_key = ? AND payload::text LIKE ?`,
		erasure.ConfirmationRoutingKey, "%"+customer+"%"))
}

func TestEraseCustomer_ASecondDeliveryChangesNothingAndConfirmsAgain(t *testing.T) {
	db := newDB(t)
	customer := "cust-" + uuid.NewString()
	mine, _ := seeded(t, db, customer)
	eraser := newEraser(t, db)
	require.NoError(t, eraser.EraseCustomer(context.Background(), customer))
	first := readCharge(t, db, mine[0].ID)

	require.NoError(t, eraser.EraseCustomer(context.Background(), customer))

	assert.Equal(t, first, readCharge(t, db, mine[0].ID), "no second tombstone id")
	got := confirmations(t, db, testKeys(t).CustomerRef(customer))
	require.Len(t, got, 2)
	assert.Equal(t, erasure.OutcomeErased, got[0].Outcome)
	assert.Equal(t, erasure.OutcomeNothingFound, got[1].Outcome)
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys(t).CustomerRef(customer)))
}

func TestEraseCustomer_AnUnknownCustomerIsNothingFoundAndStillWritesTheTombstone(t *testing.T) {
	db := newDB(t)
	customer := "never-rated-" + uuid.NewString()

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
		{"charge update", "raw", "UPDATE charges"},
		{"audit redaction", "row", "audit.redact_subject"},
		{"headers", "raw", "SET headers"},
		{"outbox scrub", "raw", "redacted"},
		{"tombstone", "raw", "INSERT INTO erased_customers"},
		{"confirmation", "create", "outbox_events"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, url := newDBWithURL(t)
			customer := "cust-" + uuid.NewString()
			mine, _ := seeded(t, db, customer)
			failWhen(t, db, tc.kind, tc.needle)

			err := newEraser(t, db).EraseCustomer(context.Background(), customer)

			require.ErrorIs(t, err, errInjected)
			clean := openDB(t, url)
			assert.Equal(t, customer, readCharge(t, clean, mine[0].ID).CustomerID, "rolled back")
			assert.Empty(t, confirmations(t, clean, testKeys(t).CustomerRef(customer)))
			assert.Zero(t, countOf(t, clean, `SELECT count(*) FROM erased_customers`))
		})
	}
}

// A blank id cannot be confirmed (the consumer wrapper never passes one): the erase is refused whole.
func TestEraseCustomer_ABlankIdIsRefusedAndChangesNothing(t *testing.T) {
	db := newDB(t)

	err := newEraser(t, db).EraseCustomer(context.Background(), " ")

	require.ErrorIs(t, err, erasure.ErrInvalidCustomerID)
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM erased_customers`))
}

// A completed order that is rated after the erase (the order saga was still running) is still a
// legal record: it is stored under a tombstone id of its own and not announced, so no bill is
// started for an account that is gone. A redelivery changes nothing.
func TestCreateCharges_AfterTheEraseStoresTombstonedChargesAndAnnouncesNothing(t *testing.T) {
	db := newDB(t)
	customer := "cust-" + uuid.NewString()
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))
	repo := newKeyedRepo(t, db)
	order := uuid.NewString()
	late := []domain.Charge{chargeFor(customer, order, "i1", domain.TypeRecurring), chargeFor(customer, order, "i1", domain.TypeOneTime)}

	for range 2 {
		var inserted []domain.Charge
		require.NoError(t, run(t, db, func(ctx context.Context) (err error) { inserted, err = repo.CreateCharges(ctx, late); return err }))
		assert.Empty(t, inserted, "nothing to announce")
	}

	a, b := readCharge(t, db, late[0].ID), readCharge(t, db, late[1].ID)
	assert.True(t, erasure.IsTombstoneID(a.CustomerID), a.CustomerID)
	assert.Equal(t, a.CustomerID, b.CustomerID)
	assert.Equal(t, late[0].Net, a.NetMinor, "the amounts are kept")
	assert.EqualValues(t, 2, countOf(t, db, `SELECT count(*) FROM charges WHERE order_id = ?`, order))
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM charges WHERE customer_id = ?`, customer))
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data::text LIKE ?`, "%"+customer+"%"),
		"the audit rows of the late write hold the tombstone, not the customer")
}

func TestCreateUsageCharge_AfterTheEraseIsRefusedAndStoresNothing(t *testing.T) {
	db := newDB(t)
	customer := "cust-" + uuid.NewString()
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))
	repo := newKeyedRepo(t, db)
	u := usageChargeFor(customer)

	err := run(t, db, func(ctx context.Context) error { _, err := repo.CreateUsageCharge(ctx, u); return err })

	require.ErrorIs(t, err, domain.ErrCustomerErased)
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM charges`))
}

func TestCustomerErased_ReadsTheLedger(t *testing.T) {
	db := newDB(t)
	ctx := context.Background()
	customer := "cust-" + uuid.NewString()
	repo := newKeyedRepo(t, db)

	erased, err := repo.CustomerErased(ctx, customer)
	require.NoError(t, err)
	assert.False(t, erased)

	require.NoError(t, newEraser(t, db).EraseCustomer(ctx, customer))
	erased, err = repo.CustomerErased(ctx, customer)
	require.NoError(t, err)
	assert.True(t, erased)

	erased, err = repo.CustomerErased(ctx, "")
	require.NoError(t, err)
	assert.False(t, erased, "no customer, nothing to check")
	erased, err = repository.NewRepo(db).CustomerErased(ctx, customer)
	require.NoError(t, err)
	assert.False(t, erased, "a repository without keys checks no ledger")

	failWhen(t, db, "row", "erased_customers")
	_, err = repo.CustomerErased(ctx, customer)
	assert.ErrorIs(t, err, errInjected)
}

func TestCreateCharges_WithoutACustomerOrWithoutKeysChecksNoLedger(t *testing.T) {
	db := newDB(t)
	customer := "cust-" + uuid.NewString()
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))
	noCustomer := chargeFor("", uuid.NewString(), "i1", domain.TypeRecurring)
	unkeyed := chargeFor(customer, uuid.NewString(), "i1", domain.TypeRecurring)

	var n []domain.Charge
	require.NoError(t, run(t, db, func(ctx context.Context) (err error) {
		n, err = newKeyedRepo(t, db).CreateCharges(ctx, []domain.Charge{noCustomer})
		return err
	}))
	assert.Len(t, n, 1)
	require.NoError(t, run(t, db, func(ctx context.Context) (err error) {
		n, err = repository.NewRepo(db).CreateCharges(ctx, []domain.Charge{unkeyed})
		return err
	}))
	assert.Len(t, n, 1, "without keys the charge is stored as it is")
	assert.Equal(t, customer, readCharge(t, db, unkeyed.ID).CustomerID)
}

func TestCreate_ALedgerFailureIsReportedAndStoresNothing(t *testing.T) {
	for _, needle := range []string{"pg_advisory_xact_lock", "erased_customers"} {
		for _, usage := range []bool{false, true} {
			t.Run(needle, func(t *testing.T) {
				db := newDB(t)
				if needle == "erased_customers" {
					failWhen(t, db, "row", needle)
				} else {
					failWhen(t, db, "raw", needle)
				}
				repo := newKeyedRepo(t, db)
				customer := "cust-" + uuid.NewString()

				err := run(t, db, func(ctx context.Context) error {
					if usage {
						_, err := repo.CreateUsageCharge(ctx, usageChargeFor(customer))
						return err
					}
					_, err := repo.CreateCharges(ctx, []domain.Charge{chargeFor(customer, uuid.NewString(), "i1", domain.TypeRecurring)})
					return err
				})

				require.ErrorIs(t, err, errInjected)
				assert.Zero(t, countOf(t, db, `SELECT count(*) FROM charges`))
			})
		}
	}
}

// The customer lock makes a charge that reads the ledger before the erase commits wait for it: after
// both finish no charge carries the real id.
func TestEraseCustomer_ConcurrentCreatesNeverLeaveAChargeUnderTheRealId(t *testing.T) {
	db := newDB(t)
	customer := "cust-" + uuid.NewString()
	repo := newKeyedRepo(t, db)
	eraser := newEraser(t, db)
	done := make(chan error, 9)
	for range 8 {
		go func() {
			done <- run(t, db, func(ctx context.Context) error {
				_, err := repo.CreateCharges(ctx, []domain.Charge{chargeFor(customer, uuid.NewString(), "i1", domain.TypeRecurring)})
				return err
			})
		}()
	}
	go func() { done <- eraser.EraseCustomer(context.Background(), customer) }()
	for range 9 {
		require.NoError(t, <-done)
	}

	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM charges WHERE customer_id = ?`, customer))
}

// The actor pseudonymisation (PERSONAL_DATA.md 4.8): a user_name equal to the customer becomes the
// tombstone on every audit row, also one that names another customer, which keeps its data; a staff
// name stays.
func TestEraseCustomer_PseudonymisesTheCustomersOwnAuditUserNameAndKeepsOthers(t *testing.T) {
	db := newDB(t)
	customer := "cust-" + uuid.NewString()
	repo := newKeyedRepo(t, db)
	other := "other-" + uuid.NewString()
	asCustomer := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, customer)
	asStaff := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "staff-anna")
	otherCharge := chargeFor(other, uuid.NewString(), "i1", domain.TypeRecurring)
	staffCharge := chargeFor(other, uuid.NewString(), "i1", domain.TypeRecurring)
	tm := repository.NewTransactionManager(db)
	require.NoError(t, tm.Run(asCustomer, func(ctx context.Context) error {
		_, err := repo.CreateCharges(ctx, []domain.Charge{otherCharge})
		return err
	}))
	require.NoError(t, tm.Run(asStaff, func(ctx context.Context) error {
		_, err := repo.CreateCharges(ctx, []domain.Charge{staffCharge})
		return err
	}))

	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))

	var names []string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'charges'
		AND new_data->>'customer_id' = ? ORDER BY action_tstamp_clk`, other).Scan(&names).Error)
	require.Len(t, names, 2)
	assert.True(t, erasure.IsTombstoneID(names[0]), names[0])
	assert.Equal(t, "staff-anna", names[1])
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, customer))
	var query *string
	require.NoError(t, db.Raw(`SELECT query FROM audit.logged_actions WHERE table_name = 'charges' AND new_data->>'id' = ?`, otherCharge.ID).Scan(&query).Error)
	assert.Nil(t, query, "the statement text of the customer's own write is cleared")
	assert.Equal(t, other, readCharge(t, db, otherCharge.ID).CustomerID, "the other customer's charge is untouched")
}
