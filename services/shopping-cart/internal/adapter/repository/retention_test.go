package repository_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/shopping-cart/internal/adapter/repository"
	"tmf/services/shopping-cart/internal/core/domain"
)

// insertCart writes a cart straight into the table with the three timestamps the pruner looks at
// (a nil pointer stores NULL), plus one item, and returns the cart id.
func insertCart(t *testing.T, db *gorm.DB, validForEnd, updatedAt, createdAt *time.Time) string {
	t.Helper()
	id := uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO carts (id, customer_id, status, total_net_amount, total_tax_amount, tax_rate,
		total_one_time_amount, total_one_time_net_amount, total_one_time_tax_amount, one_time_tax_rate, valid_for_end, updated_at, created_at)
		VALUES (?, ?, 'Active', 0, 0, 0, 0, 0, 0, 0, ?, ?, ?)`, id, uuid.NewString(), validForEnd, updatedAt, createdAt).Error)
	require.NoError(t, db.Exec(`INSERT INTO cart_items (id, cart_id, offering_id, quantity) VALUES (?, ?, ?, 1)`,
		uuid.NewString(), id, uuid.NewString()).Error)
	t.Cleanup(func() { db.Exec(`DELETE FROM carts WHERE id = ?`, id) })
	return id
}

func tp(d time.Duration) *time.Time {
	v := time.Now().UTC().Add(d)
	return &v
}

func cartExists(t *testing.T, db *gorm.DB, id string) bool {
	t.Helper()
	return count(t, db, `SELECT count(*) FROM carts WHERE id = ?`, id) == 1
}

func TestPruneCarts_DeletesOnlyTheCartsPastTheCutoffWithTheirItems(t *testing.T) {
	db := setupDB(t)
	cutoff := time.Now().UTC().Add(-7 * 24 * time.Hour)
	old := -30 * 24 * time.Hour
	abandoned := insertCart(t, db, tp(old), tp(old), tp(old))
	abandonedNoUpdate := insertCart(t, db, tp(old), nil, tp(old))
	fresh := insertCart(t, db, tp(24*time.Hour), tp(0), tp(0))
	editedAfterValidity := insertCart(t, db, tp(old), tp(-time.Hour), tp(old))
	stillValid := insertCart(t, db, tp(time.Hour), tp(old), tp(old))
	justCreated := insertCart(t, db, nil, nil, tp(-time.Hour))
	noTimestamps := insertCart(t, db, nil, nil, nil)

	carts, items, err := repository.NewRetention(db).PruneCarts(context.Background(), cutoff, 100, 1000)

	require.NoError(t, err)
	assert.GreaterOrEqual(t, carts, int64(2))
	assert.GreaterOrEqual(t, items, int64(2))
	assert.False(t, cartExists(t, db, abandoned))
	assert.False(t, cartExists(t, db, abandonedNoUpdate))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM cart_items WHERE cart_id IN ?`, []string{abandoned, abandonedNoUpdate}))
	for name, id := range map[string]string{"fresh": fresh, "edited after its validity": editedAfterValidity,
		"still valid": stillValid, "created an hour ago": justCreated, "no timestamps": noTimestamps} {
		assert.True(t, cartExists(t, db, id), name)
		assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM cart_items WHERE cart_id = ?`, id), name)
	}
	// The delete is a write of the system, and its audit copy stays for the audit retention.
	assert.Equal(t, []string{"system.shopping-cart"}, distinct(t, db, `SELECT DISTINCT user_name FROM audit.logged_actions
		WHERE action = 'D' AND table_name IN ('carts', 'cart_items') AND (original_data->>'id' = ? OR original_data->>'cart_id' = ?)`, abandoned, abandoned))
}

func TestPruneCarts_WorksInBatchesUntilNothingIsLeft(t *testing.T) {
	db := setupDB(t)
	old := -30 * 24 * time.Hour
	var ids []string
	for range 5 {
		ids = append(ids, insertCart(t, db, tp(old), tp(old), tp(old)))
	}

	carts, items, err := repository.NewRetention(db).PruneCarts(context.Background(), time.Now().Add(-time.Hour), 2, 1000)

	require.NoError(t, err)
	assert.GreaterOrEqual(t, carts, int64(5))
	assert.GreaterOrEqual(t, items, int64(5))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM carts WHERE id IN ?`, ids))
}

func TestPruneCarts_StopsAtThePerPassCapAndTheNextPassTakesTheRest(t *testing.T) {
	db := setupDB(t)
	store := repository.NewRetention(db)
	cutoff := time.Now().Add(-time.Hour)
	// Carts an earlier run left past the cutoff would take a share of the cap: clear them first.
	_, _, err := store.PruneCarts(context.Background(), cutoff, 100, 1000000)
	require.NoError(t, err)
	old := -30 * 24 * time.Hour
	var ids []string
	for range 5 {
		ids = append(ids, insertCart(t, db, tp(old), tp(old), tp(old)))
	}
	remaining := func() int64 { return count(t, db, `SELECT count(*) FROM carts WHERE id IN ?`, ids) }

	// A cap of 3 with batches of 2 deletes 2, then only 1: exactly the cap, never a whole batch over.
	carts, _, err := store.PruneCarts(context.Background(), cutoff, 2, 3)
	require.NoError(t, err)
	assert.EqualValues(t, 3, carts)
	assert.EqualValues(t, 2, remaining())

	// The next pass finds the rest; a backlog under the cap ends on the short batch.
	carts, _, err = store.PruneCarts(context.Background(), cutoff, 2, 3)
	require.NoError(t, err)
	assert.EqualValues(t, 2, carts)
	assert.Zero(t, remaining())
}

func TestPruneCarts_TheAuditRowsOfAPrunedCartAreRedactedByALaterErasure(t *testing.T) {
	db := setupDB(t)
	customer := uuid.NewString()
	c, e := personalCart(customer)
	require.NoError(t, newRepo(t, db).Save(asUser(customer), c, []domain.OutboxEvent{e}))
	old := time.Now().UTC().Add(-30 * 24 * time.Hour)
	require.NoError(t, db.Exec(`UPDATE carts SET valid_for_end = ?, updated_at = ?, created_at = ? WHERE id = ?`, old, old, old, c.ID).Error)

	carts, _, err := repository.NewRetention(db).PruneCarts(context.Background(), time.Now().Add(-time.Hour), 100, 1000)
	require.NoError(t, err)
	require.GreaterOrEqual(t, carts, int64(1))
	require.False(t, cartExists(t, db, c.ID))
	// The pruned cart is gone, but its audit copies keep the customer (the 13 month audit retention).
	named := `SELECT count(*) FROM audit.logged_actions WHERE (original_data->>'customer_id' = ? OR new_data->>'customer_id' = ?)`
	require.NotZero(t, count(t, db, named, customer, customer))
	require.NotZero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE action = 'D' AND table_name = 'carts'
		AND original_data->>'id' = ? AND original_data->>'customer_id' = ?`, c.ID, customer))

	// The customer's erasure finds no cart, yet redacts those audit rows.
	require.NoError(t, newEraser(t, db).EraseCustomer(asUser(customer), customer))

	assert.Zero(t, count(t, db, named, customer, customer), "no audit row names the customer")
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE original_data::text LIKE ? OR new_data::text LIKE ?`,
		"%"+customer+"%", "%"+customer+"%"))
	assert.NotZero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE action = 'D' AND table_name = 'carts'
		AND original_data->>'id' = ? AND original_data->>'customer_id' LIKE 'erased-%' AND (original_data->>'redacted')::boolean`, c.ID),
		"the delete of the pruned cart is kept, redacted")
}

func TestPruneCarts_StopsWhenTheContextEnds(t *testing.T) {
	db := setupDB(t)
	id := insertCart(t, db, tp(-30*24*time.Hour), tp(-30*24*time.Hour), tp(-30*24*time.Hour))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	carts, items, err := repository.NewRetention(db).PruneCarts(ctx, time.Now(), 10, 1000)

	assert.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, carts+items)
	assert.True(t, cartExists(t, db, id))
}

func TestPruneCarts_AFailedStatementRollsTheBatchBack(t *testing.T) {
	steps := []struct{ name, kind, needle string }{
		{"audit identity", "raw", "set_config"},
		{"read the carts", "row", "FOR UPDATE SKIP LOCKED"},
		{"delete the items", "delete", "cart_items"},
		{"delete the carts", "delete", "carts"},
	}
	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			db := setupDB(t)
			id := insertCart(t, db, tp(-30*24*time.Hour), tp(-30*24*time.Hour), tp(-30*24*time.Hour))
			failWhen(t, db, step.kind, step.needle)

			carts, items, err := repository.NewRetention(db).PruneCarts(context.Background(), time.Now().Add(-time.Hour), 10, 1000)

			require.ErrorIs(t, err, errInjected)
			assert.Zero(t, carts+items)
			assert.True(t, cartExists(t, db, id))
			assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM cart_items WHERE cart_id = ?`, id))
		})
	}
}

func TestPruneLedger_DeletesTheRowsPastTheRetention(t *testing.T) {
	db := setupDB(t)
	oldRef, freshRef := "ledger-old-"+uuid.NewString(), "ledger-fresh-"+uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO erased_customers (customer_ref, erased_at) VALUES (?, now() - interval '200 days'), (?, now())`, oldRef, freshRef).Error)
	t.Cleanup(func() { db.Exec(`DELETE FROM erased_customers WHERE customer_ref IN ?`, []string{oldRef, freshRef}) })

	removed, err := repository.NewRetention(db).PruneLedger(context.Background(), 90*24*time.Hour)

	require.NoError(t, err)
	assert.GreaterOrEqual(t, removed, int64(1))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, oldRef))
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, freshRef))
}

func TestPruneLedger_ReportsAFailure(t *testing.T) {
	db := setupDB(t)
	failWhen(t, db, "raw", "erased_customers")

	removed, err := repository.NewRetention(db).PruneLedger(context.Background(), 90*24*time.Hour)

	assert.ErrorIs(t, err, errInjected)
	assert.Zero(t, removed)
}
