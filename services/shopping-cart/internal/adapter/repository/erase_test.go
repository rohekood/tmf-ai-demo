package repository_test

import (
	"context"
	"encoding/json"
	"fmt"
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
	"tmf/services/shopping-cart/internal/adapter/repository"
	"tmf/services/shopping-cart/internal/core/domain"
	"tmf/services/shopping-cart/internal/core/ports"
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

func newRepo(t *testing.T, db *gorm.DB) ports.CartRepository {
	t.Helper()
	return repository.NewCartRepository(db, repository.WithErasureKeys(testKeys(t)))
}

// asUser is a context the way a consumed message of that user has it: the X-User-ID, the BFF's user
// and the bearer token (the three the publisher copies into message headers), and a correlation id.
func asUser(id string) context.Context {
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, id)
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyUser, id)
	ctx = context.WithValue(ctx, rabbitmq.Key(rabbitmq.HeaderAuthorization), "Bearer secret-of-"+id)
	return context.WithValue(ctx, rabbitmq.ContextKeyCorrelationID, "corr-"+id[:8])
}

// A cart of the customer with one item whose configuration carries a place id, and the cart-updated
// event naming the customer (the whole cart, as the service publishes it).
func personalCart(customer string) (*domain.Cart, domain.OutboxEvent) {
	cart := newCart(domain.CartItem{
		ID: uuid.NewString(), OfferingID: uuid.NewString(), Quantity: 2, UnitAmount: 24.95, Currency: "EUR",
		ProductConfig: map[string]string{"placeId": "geo-9"},
	})
	cart.CustomerID = customer
	cart.TotalPriceAmount = 49.9
	cart.TotalPriceCurrency = "EUR"
	cart.ValidForEnd = time.Now().UTC().Add(time.Hour)
	payload, _ := json.Marshal(cart)
	return cart, domain.OutboxEvent{
		ID: uuid.NewString(), Topic: rabbitmq.EvtCartSessionUpdated, Payload: payload,
		Status: domain.OutboxStatusPending, CreatedAt: time.Now().UTC(),
	}
}

type seededCart struct {
	cart  *domain.Cart
	event domain.OutboxEvent
}

// seeded stores two carts of the customer, saved as the customer, one cart of another customer, an
// add-failed event addressed to the customer by header only, and an old PUBLISHED row.
func seeded(t *testing.T, db *gorm.DB, customer string) (mine []seededCart, other seededCart) {
	t.Helper()
	repo := newRepo(t, db)
	ctx := asUser(customer)
	for range 2 {
		c, e := personalCart(customer)
		require.NoError(t, repo.Save(ctx, c, []domain.OutboxEvent{e}))
		mine = append(mine, seededCart{c, e})
	}
	require.NoError(t, db.Exec(`UPDATE outbox_events SET status = 'PUBLISHED' WHERE id = ?`, mine[1].event.ID).Error)
	c, e := personalCart(uuid.NewString())
	require.NoError(t, repo.Save(asUser(c.CustomerID), c, []domain.OutboxEvent{e}))
	other = seededCart{c, e}

	failed := domain.OutboxEvent{ID: uuid.NewString(), Topic: rabbitmq.EvtCartItemAddFailed,
		Payload: []byte(`{"eventType":"evt.cart.item.add_failed","cartId":"` + mine[0].cart.ID + `"}`),
		Status:  domain.OutboxStatusPending, CreatedAt: time.Now().UTC()}
	require.NoError(t, repository.NewEventStore(db, repository.WithErasureKeys(testKeys(t))).SaveEvents(ctx, []domain.OutboxEvent{failed}))
	require.NoError(t, db.Exec(`UPDATE outbox_events SET created_at = now() - interval '30 days', status = 'PUBLISHED' WHERE id = ?`,
		failed.ID).Error)
	// a second, still pending, addressed to the customer
	pending := failed
	pending.ID = uuid.NewString()
	require.NoError(t, repository.NewEventStore(db, repository.WithErasureKeys(testKeys(t))).SaveEvents(ctx, []domain.OutboxEvent{pending}))
	require.NoError(t, db.Exec(`UPDATE outbox_events SET payload = jsonb_set(payload, '{marker}', to_jsonb(?::text)) WHERE id = ?`,
		"pending-by-header", pending.ID).Error)
	return mine, other
}

type outboxRow struct {
	ID      string
	Topic   string
	Status  string
	Payload string
	Headers *string
}

func outboxRowOf(t *testing.T, db *gorm.DB, id string) outboxRow {
	t.Helper()
	var r outboxRow
	require.NoError(t, db.Raw(`SELECT id, topic, status, payload::text AS payload, headers::text AS headers FROM outbox_events WHERE id = ?`, id).Scan(&r).Error)
	return r
}

func count(t *testing.T, db *gorm.DB, query string, args ...any) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Raw(query, args...).Scan(&n).Error)
	return n
}

func confirmations(t *testing.T, db *gorm.DB, ref string) []outboxRow {
	t.Helper()
	var rows []outboxRow
	require.NoError(t, db.Raw(`SELECT id, topic, status, payload::text AS payload, headers::text AS headers FROM outbox_events
		WHERE topic = ? AND payload->>'customerRef' = ? ORDER BY created_at, id`, erasure.ConfirmationRoutingKey, ref).Scan(&rows).Error)
	return rows
}

func confirmationBody(t *testing.T, r outboxRow) erasure.Confirmation {
	t.Helper()
	var c erasure.Confirmation
	require.NoError(t, json.Unmarshal([]byte(r.Payload), &c))
	return c
}

func TestEraseCustomer_DeletesTheCartsRedactsTheAuditScrubsTheOutboxAndConfirms(t *testing.T) {
	db := setupDB(t)
	customer := uuid.NewString()
	mine, other := seeded(t, db, customer)
	cartIDs := []string{mine[0].cart.ID, mine[1].cart.ID}
	itemIDs := []string{mine[0].cart.Items[0].ID, mine[1].cart.Items[0].ID}
	require.NotZero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, customer), "the seed wrote audit rows as the customer")

	// The customer deletes their own account: the context carries the customer's own id.
	require.NoError(t, newEraser(t, db).EraseCustomer(asUser(customer), customer))

	// The carts and their items are gone; another customer's cart is not.
	assert.Zero(t, count(t, db, `SELECT count(*) FROM carts WHERE customer_id = ?`, customer))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM carts WHERE id IN ?`, cartIDs))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM cart_items WHERE id IN ?`, itemIDs))
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM carts WHERE id = ?`, other.cart.ID))
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM cart_items WHERE cart_id = ?`, other.cart.ID))

	// The audit copies stay but are redacted: no row names the customer or the place, the items'
	// configuration is gone, the rows carry the tombstone and the redacted marker.
	allIDs := append(append([]string{}, cartIDs...), itemIDs...)
	for _, needle := range []string{customer, "geo-9", "placeId", "product_config"} {
		assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions
			WHERE table_name IN ('carts', 'cart_items') AND (original_data->>'id' IN ? OR new_data->>'id' IN ?)
			AND (original_data::text LIKE ? OR new_data::text LIKE ?)`, allIDs, allIDs, "%"+needle+"%", "%"+needle+"%"), needle)
	}
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'cart_items'
		AND (original_data->>'cart_id' IN ? OR new_data->>'cart_id' IN ?)`, cartIDs, cartIDs), "the items' audit rows no longer name their cart")
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'carts'
		AND (original_data->>'customer_id' = ? OR new_data->>'customer_id' = ?)`, customer, customer))
	assert.NotZero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'carts'
		AND new_data->>'id' IN ? AND new_data->>'customer_id' LIKE 'erased-%' AND (new_data->>'redacted')::boolean`, cartIDs))
	assert.NotZero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'cart_items'
		AND original_data->>'id' IN ? AND original_data->>'cart_id' LIKE 'erased-%' AND (original_data->>'redacted')::boolean`, itemIDs))
	// Another customer's audit rows are untouched.
	assert.NotZero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'carts'
		AND new_data->>'customer_id' = ?`, other.cart.CustomerID))

	// The erase ran as the system: the rows it wrote (the deletes) never name the customer, and the
	// customer's own earlier rows were pseudonymised (migration 000010), so none names them.
	assert.Equal(t, []string{"system.shopping-cart"}, distinct(t, db, `SELECT DISTINCT user_name FROM audit.logged_actions
		WHERE action = 'D' AND table_name IN ('carts', 'cart_items') AND original_data->>'id' IN ?`, append(append([]string{}, cartIDs...), itemIDs...)))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, customer))
	assert.NotZero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name LIKE 'erased-%' AND table_name = 'carts'`),
		"the customer's own writes now name the tombstone")

	// The outbox: the rows naming the customer lose payload and headers, the pending one is DEAD, the
	// published one younger than the retention is scrubbed as well; the row addressed to the customer by
	// header loses it (and a pending one is DEAD); another customer's row is untouched.
	pending, published := outboxRowOf(t, db, mine[0].event.ID), outboxRowOf(t, db, mine[1].event.ID)
	assert.Equal(t, "DEAD", pending.Status)
	assert.Equal(t, "PUBLISHED", published.Status)
	for _, r := range []outboxRow{pending, published} {
		assert.JSONEq(t, `{"redacted": true}`, r.Payload)
		assert.Nil(t, r.Headers)
	}
	untouched := outboxRowOf(t, db, other.event.ID)
	assert.Equal(t, "PENDING", untouched.Status)
	assert.Contains(t, untouched.Payload, other.cart.CustomerID)
	assert.NotNil(t, untouched.Headers)
	assert.Zero(t, count(t, db, `SELECT count(*) FROM outbox_events WHERE headers::text LIKE ? OR (payload::text LIKE ? AND created_at > now() - interval '7 days')`,
		"%"+customer+"%", "%"+customer+"%"))
	var byHeader []outboxRow
	require.NoError(t, db.Raw(`SELECT id, topic, status, payload::text AS payload, headers::text AS headers FROM outbox_events
		WHERE topic = ? AND payload->>'cartId' = ?`, rabbitmq.EvtCartItemAddFailed, mine[0].cart.ID).Scan(&byHeader).Error)
	require.Len(t, byHeader, 2)
	for _, r := range byHeader {
		assert.Nil(t, r.Headers)
		if strings.Contains(r.Payload, "pending-by-header") {
			assert.Equal(t, "DEAD", r.Status, "nobody is left to tell")
		} else {
			assert.Equal(t, "PUBLISHED", r.Status)
		}
	}

	// The ledger holds the HMAC, never the id; the confirmation names the HMAC and carries the correlation
	// id only: no user, no X-User-ID, no Authorization (the context had all three, as the customer).
	ref := testKeys(t).CustomerRef(customer)
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, ref))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref LIKE ?`, "%"+customer+"%"))
	conf := confirmations(t, db, ref)
	require.Len(t, conf, 1)
	assert.Equal(t, "PENDING", conf[0].Status)
	assert.NotContains(t, conf[0].Payload, customer)
	body := confirmationBody(t, conf[0])
	assert.Equal(t, erasure.OutcomeErased, body.Outcome)
	assert.Equal(t, "shopping-cart", body.Service)
	assert.Equal(t, map[string]int64{"carts": 2, "cart_items": 2, "audit.logged_actions": body.Counts["audit.logged_actions"], "outbox_events": body.Counts["outbox_events"]}, body.Counts)
	assert.EqualValues(t, 2, body.Counts["carts"])
	assert.NotZero(t, body.Counts["audit.logged_actions"])
	assert.NotZero(t, body.Counts["outbox_events"])
	require.NotNil(t, conf[0].Headers)
	assert.JSONEq(t, `{"X-Correlation-ID": "corr-`+customer[:8]+`"}`, *conf[0].Headers)
	assert.NotContains(t, *conf[0].Headers, customer)
	assert.NotContains(t, *conf[0].Headers, "Bearer")

	// A second delivery changes nothing, adds no second tombstone and confirms again.
	snapshot := count(t, db, `SELECT count(*) FROM audit.logged_actions`)
	require.NoError(t, newEraser(t, db).EraseCustomer(asUser(customer), customer))
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, ref))
	conf = confirmations(t, db, ref)
	require.Len(t, conf, 2)
	assert.Equal(t, erasure.OutcomeNothingFound, confirmationBody(t, conf[1]).Outcome)
	assert.Equal(t, snapshot, count(t, db, `SELECT count(*) FROM audit.logged_actions`))
	for _, c := range conf {
		require.NotNil(t, c.Headers)
		assert.NotContains(t, *c.Headers, customer)
	}
}

func distinct(t *testing.T, db *gorm.DB, query string, args ...any) []string {
	t.Helper()
	var out []string
	require.NoError(t, db.Raw(query, args...).Scan(&out).Error)
	return out
}

func TestEraseCustomer_AnUnknownCustomerIsNothingFoundAndStillWritesTheTombstone(t *testing.T) {
	db := setupDB(t)
	customer := uuid.NewString()

	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))

	ref := testKeys(t).CustomerRef(customer)
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, ref))
	conf := confirmations(t, db, ref)
	require.Len(t, conf, 1)
	assert.Equal(t, erasure.OutcomeNothingFound, confirmationBody(t, conf[0]).Outcome)
	assert.Nil(t, conf[0].Headers, "no context, no headers")
}

// An id from Customer Management need not be a uuid: the erase must not fail on it (the cart column is a uuid).
func TestEraseCustomer_AnIdThatIsNotAUUIDIsNothingFound(t *testing.T) {
	db := setupDB(t)
	id := "cust-" + uuid.NewString()

	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), id))

	conf := confirmations(t, db, testKeys(t).CustomerRef(id))
	require.Len(t, conf, 1)
	assert.Equal(t, erasure.OutcomeNothingFound, confirmationBody(t, conf[0]).Outcome)
}

func TestEraseCustomer_ABlankIdIsRefusedAndWritesNothing(t *testing.T) {
	db := setupDB(t)

	err := newEraser(t, db).EraseCustomer(context.Background(), " ")

	require.ErrorIs(t, err, erasure.ErrInvalidCustomerID)
	assert.Zero(t, count(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys(t).CustomerRef(" ")))
}

// The error text of a failed erase reaches the retries, the logs and the DLQ: it never names the customer.
func TestEraseCustomer_ErrorsNameNoCustomer(t *testing.T) {
	db := setupDB(t)
	customer := uuid.NewString()
	failWhen(t, db, "raw", "erased_customers")

	err := newEraser(t, db).EraseCustomer(asUser(customer), customer)

	require.ErrorIs(t, err, errInjected)
	assert.NotContains(t, err.Error(), customer)
}

// Every statement of the erase is one transaction: whichever fails, nothing is committed, not even the tombstone.
func TestEraseCustomer_AFailedStatementRollsEverythingBack(t *testing.T) {
	steps := []struct{ name, kind, needle string }{
		{"audit identity", "raw", "set_config"},
		{"customer lock", "raw", "pg_advisory_xact_lock"},
		{"read the carts", "query", "carts"},
		{"delete the items", "delete", "cart_items"},
		{"delete the carts", "delete", "carts"},
		{"redact the audit", "row", "redact_subject"},
		{"scrub by header", "raw", "headers->>'X-User-ID'"},
		{"null the headers", "raw", "SET headers = NULL WHERE payload"},
		{"scrub the payload", "raw", `'{"redacted": true}'`},
		{"tombstone", "raw", "INSERT INTO erased_customers"},
		{"confirmation", "create", "outbox_events"},
	}
	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			db := setupDB(t)
			customer := uuid.NewString()
			mine, _ := seeded(t, db, customer)
			failWhen(t, db, step.kind, step.needle)

			err := newEraser(t, db).EraseCustomer(asUser(customer), customer)

			require.ErrorIs(t, err, errInjected)
			assert.EqualValues(t, 2, count(t, db, `SELECT count(*) FROM carts WHERE customer_id = ?`, customer))
			assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM cart_items WHERE cart_id = ?`, mine[0].cart.ID))
			assert.Zero(t, count(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys(t).CustomerRef(customer)))
			assert.NotContains(t, outboxRowOf(t, db, mine[0].event.ID).Payload, `"redacted"`)
		})
	}
}

// After the erase, a late write for the customer is dropped; a late write by the customer's id for
// somebody else's (or nobody's) cart is a write of the system.
func TestGuard_LateWritesAfterTheErase(t *testing.T) {
	db := setupDB(t)
	customer := uuid.NewString()
	seeded(t, db, customer)
	require.NoError(t, newEraser(t, db).EraseCustomer(asUser(customer), customer))
	repo := newRepo(t, db)

	t.Run("a cart of the erased customer is not stored and queues nothing", func(t *testing.T) {
		direct, directEvt := personalCart(customer)
		require.NoError(t, repo.Save(asUser(customer), direct, []domain.OutboxEvent{directEvt}))
		locked, lockedEvt := personalCart(customer)
		require.NoError(t, repo.WithCartLock(asUser(customer), locked.ID, func(ctx context.Context) error {
			return repo.Save(ctx, locked, []domain.OutboxEvent{lockedEvt})
		}))
		for _, c := range []struct {
			cart *domain.Cart
			evt  domain.OutboxEvent
		}{{direct, directEvt}, {locked, lockedEvt}} {
			assert.Zero(t, count(t, db, `SELECT count(*) FROM carts WHERE id = ?`, c.cart.ID))
			assert.Zero(t, count(t, db, `SELECT count(*) FROM outbox_events WHERE id = ?`, c.evt.ID))
			assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data->>'id' = ?`, c.cart.ID))
		}
	})

	t.Run("a late add that spells the customer id another way is dropped too", func(t *testing.T) {
		for name, spelling := range map[string]string{
			"upper case": strings.ToUpper(customer), "braced": "{" + customer + "}", "unhyphenated": strings.ReplaceAll(customer, "-", ""),
		} {
			late, lateEvt := personalCart(strings.ToUpper(customer))
			require.NoError(t, repo.Save(asUser(spelling), late, []domain.OutboxEvent{lateEvt}), name)
			assert.Zero(t, count(t, db, `SELECT count(*) FROM carts WHERE id = ?`, late.ID), name)
			assert.Zero(t, count(t, db, `SELECT count(*) FROM outbox_events WHERE id = ?`, lateEvt.ID), name)
			assert.Zero(t, count(t, db, `SELECT count(*) FROM carts WHERE customer_id::text = ?`, customer), name)
		}
	})

	t.Run("a write by the erased customer's id on a cart without a customer is a write of the system", func(t *testing.T) {
		for name, ctx := range map[string]context.Context{
			"X-User-ID and user": asUser(customer),
			"user only":          context.WithValue(context.WithValue(context.Background(), rabbitmq.ContextKeyUser, customer), rabbitmq.ContextKeyCorrelationID, "corr-x"),
		} {
			cart := newCart(newItem())
			evt := newEvent()
			require.NoError(t, repo.WithCartLock(ctx, cart.ID, func(ctx context.Context) error {
				return repo.Save(ctx, cart, []domain.OutboxEvent{evt})
			}), name)

			assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM carts WHERE id = ?`, cart.ID), name)
			assert.Equal(t, []string{"system.shopping-cart"}, distinct(t, db, `SELECT DISTINCT user_name FROM audit.logged_actions
				WHERE table_name IN ('carts', 'cart_items') AND new_data->>'id' IN ?`, []string{cart.ID, cart.Items[0].ID}), name)
			row := outboxRowOf(t, db, evt.ID)
			if row.Headers != nil {
				assert.NotContains(t, *row.Headers, customer, name)
				assert.NotContains(t, *row.Headers, "X-User-ID", name)
				assert.NotContains(t, *row.Headers, `"user"`, name)
				assert.Contains(t, *row.Headers, "X-Correlation-ID", name)
			}
			assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ? AND new_data->>'id' = ?`, customer, cart.ID), name)
		}
	})

	t.Run("a write outside the cart lock is a write of the system too", func(t *testing.T) {
		cart := newCart()
		evt := newEvent()
		require.NoError(t, repo.Save(asUser(customer), cart, []domain.OutboxEvent{evt}))
		assert.Equal(t, []string{"system.shopping-cart"}, distinct(t, db, `SELECT DISTINCT user_name FROM audit.logged_actions WHERE new_data->>'id' = ?`, cart.ID))
		require.NotNil(t, outboxRowOf(t, db, evt.ID).Headers)
		assert.JSONEq(t, `{"X-Correlation-ID": "corr-`+customer[:8]+`"}`, *outboxRowOf(t, db, evt.ID).Headers)
	})

	t.Run("an event addressed to the erased customer is not stored", func(t *testing.T) {
		store := repository.NewEventStore(db, repository.WithErasureKeys(testKeys(t)))
		evt := newEvent()
		require.NoError(t, store.SaveEvents(asUser(customer), []domain.OutboxEvent{evt}))
		assert.Zero(t, count(t, db, `SELECT count(*) FROM outbox_events WHERE id = ?`, evt.ID))
	})

	t.Run("a live customer's write keeps its user", func(t *testing.T) {
		other := uuid.NewString()
		cart, evt := personalCart(other)
		require.NoError(t, repo.Save(asUser(other), cart, []domain.OutboxEvent{evt}))
		assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM carts WHERE id = ?`, cart.ID))
		row := outboxRowOf(t, db, evt.ID)
		require.NotNil(t, row.Headers)
		assert.Contains(t, *row.Headers, other, "a live customer's write keeps its user")
		assert.Equal(t, []string{other}, distinct(t, db, `SELECT DISTINCT user_name FROM audit.logged_actions WHERE table_name = 'carts' AND new_data->>'id' = ?`, cart.ID))
	})
}

// The write checks the ledger after it holds the customer's lock: an erase that commits while a write
// waits for the lock is seen by it.
func TestGuard_AWriteThatWaitsForTheCustomerLockSeesTheTombstone(t *testing.T) {
	db := setupDB(t)
	customer := uuid.NewString()
	ref := testKeys(t).CustomerRef(customer)
	repo := newRepo(t, db)

	tx := db.Begin()
	require.NoError(t, tx.Error)
	require.NoError(t, tx.Exec("SELECT pg_advisory_xact_lock(?, hashtext(?))", int32(0x47445052), ref).Error)

	cart, evt := personalCart(customer)
	done := make(chan error, 1)
	go func() { done <- repo.Save(asUser(customer), cart, []domain.OutboxEvent{evt}) }()
	select {
	case err := <-done:
		_ = tx.Rollback()
		t.Fatalf("the write did not wait for the customer's lock: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	require.NoError(t, tx.Exec(erasure.LedgerInsertSQL, ref).Error)
	require.NoError(t, tx.Commit().Error)

	require.NoError(t, <-done)
	assert.Zero(t, count(t, db, `SELECT count(*) FROM carts WHERE id = ?`, cart.ID))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM outbox_events WHERE id = ?`, evt.ID))
}

// The erase waits for a write that holds the customer's lock, then deletes what it stored.
func TestGuard_TheEraseWaitsForAWriteInFlight(t *testing.T) {
	db := setupDB(t)
	customer := uuid.NewString()
	repo := newRepo(t, db)
	cart, evt := personalCart(customer)
	inside, release := make(chan struct{}), make(chan struct{})
	saved := make(chan error, 1)
	go func() {
		saved <- repo.WithCartLock(asUser(customer), cart.ID, func(ctx context.Context) error {
			if err := repo.Save(ctx, cart, []domain.OutboxEvent{evt}); err != nil {
				return err
			}
			close(inside)
			<-release
			return nil
		})
	}()
	<-inside
	erased := make(chan error, 1)
	go func() { erased <- newEraser(t, db).EraseCustomer(asUser(customer), customer) }()
	select {
	case err := <-erased:
		close(release)
		t.Fatalf("the erase did not wait for the write in flight: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	close(release)
	require.NoError(t, <-saved)
	require.NoError(t, <-erased)

	assert.Zero(t, count(t, db, `SELECT count(*) FROM carts WHERE id = ?`, cart.ID), "the erase deleted the cart the write stored")
	assert.NotContains(t, outboxRowOf(t, db, evt.ID).Payload, customer)
}

// Many writes race the erase of their customer: whichever order they commit in, no cart of the
// customer is left once both are done.
func TestGuard_WritesRacingTheEraseLeaveNoCart(t *testing.T) {
	db := setupDB(t)
	repo := newRepo(t, db)
	for i := range 12 {
		customer := uuid.NewString()
		var carts []*domain.Cart
		var wg sync.WaitGroup
		for range 4 {
			cart, evt := personalCart(customer)
			carts = append(carts, cart)
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = repo.WithCartLock(asUser(customer), cart.ID, func(ctx context.Context) error {
					return repo.Save(ctx, cart, []domain.OutboxEvent{evt})
				})
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.NoError(t, newEraser(t, db).EraseCustomer(asUser(customer), customer))
		}()
		wg.Wait()
		assert.Zero(t, count(t, db, `SELECT count(*) FROM carts WHERE customer_id = ?`, customer), fmt.Sprintf("round %d", i))
		for _, c := range carts {
			assert.Zero(t, count(t, db, `SELECT count(*) FROM cart_items WHERE cart_id = ?`, c.ID), fmt.Sprintf("round %d", i))
		}
	}
}

// failNth fails the n-th statement (1-based) of the kind that contains needle.
func failNth(t *testing.T, db *gorm.DB, kind, needle string, n int) {
	t.Helper()
	calls := 0
	fn := func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), needle) {
			if calls++; calls == n {
				_ = tx.AddError(errInjected)
			}
		}
	}
	switch kind {
	case "raw":
		require.NoError(t, db.Callback().Raw().Before("gorm:raw").Register("failnth:raw:"+needle, fn))
	default:
		require.NoError(t, db.Callback().Row().Before("gorm:row").Register("failnth:row:"+needle, fn))
	}
}

func TestGuard_FailuresAreReturnedAndStoreNothing(t *testing.T) {
	steps := []struct {
		name, kind, needle string
		nth                int
		customer, actor    bool // which ids the write names
	}{
		{"customer lock", "raw", "pg_advisory_xact_lock", 1, true, false},
		{"the second lock", "raw", "pg_advisory_xact_lock", 2, true, true},
		{"customer ledger", "row", "SELECT EXISTS", 1, true, false},
		{"actor ledger", "row", "SELECT EXISTS", 2, true, true},
		{"switching to the system user", "raw", "set_config", 2, false, true},
	}
	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			db := setupDB(t)
			actor := uuid.NewString()
			// The actor is erased only in the last case; the others need a live ledger, so erase it first there.
			if step.name == "switching to the system user" {
				require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), actor))
			}
			failNth(t, db, step.kind, step.needle, step.nth)
			cart, evt := newCart(), newEvent()
			if step.customer {
				cart.CustomerID = uuid.NewString()
			}
			ctx := context.Background()
			if step.actor {
				ctx = asUser(actor)
			}

			err := newRepo(t, db).Save(ctx, cart, []domain.OutboxEvent{evt})

			require.ErrorIs(t, err, errInjected)
			assert.Zero(t, count(t, db, `SELECT count(*) FROM carts WHERE id = ?`, cart.ID))
			assert.Zero(t, count(t, db, `SELECT count(*) FROM outbox_events WHERE id = ?`, evt.ID))
		})
	}

	t.Run("the event store fails on the ledger", func(t *testing.T) {
		db := setupDB(t)
		failNth(t, db, "row", "SELECT EXISTS", 1)
		evt := newEvent()

		err := repository.NewEventStore(db, repository.WithErasureKeys(testKeys(t))).SaveEvents(asUser(uuid.NewString()), []domain.OutboxEvent{evt})

		require.ErrorIs(t, err, errInjected)
		assert.Zero(t, count(t, db, `SELECT count(*) FROM outbox_events WHERE id = ?`, evt.ID))
	})
}

// Without keys there is no ledger: a repository built without WithErasureKeys behaves as before.
func TestGuard_WithoutKeysEveryWriteGoesThrough(t *testing.T) {
	db := setupDB(t)
	customer := uuid.NewString()
	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))
	cart, evt := personalCart(customer)

	require.NoError(t, repository.NewCartRepository(db).Save(asUser(customer), cart, []domain.OutboxEvent{evt}))

	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM carts WHERE id = ?`, cart.ID))
}

// The erase pseudonymises the audit user_name of the customer's own self-service writes
// (PERSONAL_DATA.md 4.8, owner decision 2026-12-29): the customer's pre-erase row gets the tombstone
// id, a staff name stays. The near-miss actor differs only in case and sits on a row found by its
// data: it is another user, so its name stays (an exact match, not lower()).
// The exact audit.user_name match is right because the actor is canonicalised when recorded (WithUser).
func TestEraseCustomer_PseudonymisesTheCustomersOwnAuditUserNameAndKeepsOthers(t *testing.T) {
	db := setupDB(t)
	repo := newRepo(t, db)
	customer := uuid.NewString()
	nearMiss := strings.ToUpper(customer)
	require.NotEqual(t, customer, nearMiss)

	carts := map[string]*domain.Cart{} // the actor the row was written as -> the cart
	for _, actor := range []string{customer, "staff.bob", nearMiss} {
		cart, evt := personalCart(customer)
		require.NoError(t, repo.Save(asUser(actor), cart, []domain.OutboxEvent{evt}))
		carts[actor] = cart
	}
	userNames := func(actor string) []string {
		return distinct(t, db, `SELECT DISTINCT user_name FROM audit.logged_actions
			WHERE table_name IN ('carts', 'cart_items') AND action = 'I' AND (new_data->>'id' IN ? OR new_data->>'cart_id' = ?)`,
			[]string{carts[actor].ID, carts[actor].Items[0].ID}, carts[actor].ID)
	}
	require.Equal(t, []string{customer}, userNames(customer), "the fixture wrote the row as the customer")

	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))

	own := userNames(customer)
	require.Len(t, own, 1)
	assert.True(t, erasure.IsTombstoneID(own[0]), "the customer's own write names the tombstone: %v", own)
	assert.Equal(t, []string{"staff.bob"}, userNames("staff.bob"), "staff on the customer's cart stays")
	upper := userNames(nearMiss)
	require.Len(t, upper, 1)
	assert.True(t, erasure.IsTombstoneID(upper[0]), "an actor that arrived in upper case was recorded canonical, so it is pseudonymised too: %v", upper)
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, customer))
}

// An id in another form of the same uuid (upper case) erases the same customer: the carts and the
// audit rows are matched by the canonical id, not by the spelling the command carried.
func TestEraseCustomer_ANonCanonicalUuidErasesTheSameCustomer(t *testing.T) {
	db := setupDB(t)
	customer := uuid.NewString()
	mine, _ := seeded(t, db, customer)

	require.NoError(t, newEraser(t, db).EraseCustomer(asUser(customer), strings.ToUpper(customer)))

	assert.Zero(t, count(t, db, `SELECT count(*) FROM carts WHERE customer_id::text = ?`, customer))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ? OR new_data::text LIKE ?`, customer, "%"+customer+"%"))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM carts WHERE id = ?`, mine[0].cart.ID))
}

// The audit actor is the customer id as the audit trigger records it, and the erase matches it
// exactly: the id is canonicalised (lower case, hyphenated) when app.current_user is set, so an actor
// that arrived in another case is still pseudonymised.
func TestWithUser_RecordsAUuidActorInCanonicalForm(t *testing.T) {
	db := setupDB(t)
	customer := uuid.NewString()
	for name, actor := range map[string]string{
		"upper case": strings.ToUpper(customer), "braced": "{" + customer + "}", "unhyphenated": strings.ReplaceAll(customer, "-", ""),
	} {
		cart, ev := personalCart(customer)
		require.NoError(t, newRepo(t, db).Save(asUser(actor), cart, []domain.OutboxEvent{ev}), name)
		assert.Equal(t, []string{customer}, distinct(t, db, `SELECT DISTINCT user_name FROM audit.logged_actions
			WHERE table_name = 'carts' AND new_data->>'id' = ?`, cart.ID), name)
	}

	// An actor that is not a uuid (a staff or operator subject) is recorded as given.
	cart, ev := personalCart(customer)
	require.NoError(t, newRepo(t, db).Save(asUser("Auth0|Staff-1"), cart, []domain.OutboxEvent{ev}))
	assert.Equal(t, []string{"Auth0|Staff-1"}, distinct(t, db, `SELECT DISTINCT user_name FROM audit.logged_actions
		WHERE table_name = 'carts' AND new_data->>'id' = ?`, cart.ID))
}

func TestEraseCustomer_PseudonymisesAnActorRecordedInAnotherCase(t *testing.T) {
	db := setupDB(t)
	customer := uuid.NewString()
	cart, ev := personalCart(customer)
	require.NoError(t, newRepo(t, db).Save(asUser(strings.ToUpper(customer)), cart, []domain.OutboxEvent{ev}))

	require.NoError(t, newEraser(t, db).EraseCustomer(asUser(customer), customer))

	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE lower(user_name) = ?`, customer),
		"no audit row names the customer, whatever the case it was recorded in")
	assert.NotZero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name LIKE 'erased-%' AND table_name = 'carts'`))
}
