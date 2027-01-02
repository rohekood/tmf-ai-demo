package repository

import (
	"context"
	"time"

	"gorm.io/gorm"

	"tmf/pkg/erasure"
)

// Retention deletes the data whose retention has ended: abandoned carts and the rows of the
// tombstone ledger (docs/architecture/PERSONAL_DATA.md s.3.7 and 4.5 item 4).
type Retention struct {
	db *gorm.DB
}

// NewRetention builds the retention store.
func NewRetention(db *gorm.DB) *Retention { return &Retention{db: db} }

// PruneCarts deletes the carts that were last valid or last touched before the cutoff, with their
// items, and returns how many carts and items went. A cart counts from the latest of valid_for_end
// (set once, 24 hours after the first add), updated_at and created_at, so a cart that is still being
// edited after its valid_for_end is never taken; a cart with none of the three is kept. It works in
// batches of at most batch carts, each in its own short transaction as the system user, and stops
// when a batch comes back short, maxCarts carts went in this pass (the rest is the next pass's, so a
// first run on a large backlog cannot hold the pool for long) or ctx ends. Rows another transaction holds are skipped and found
// on the next run. The audit copies of the deleted rows are the audit retention's (13 months).
func (r *Retention) PruneCarts(ctx context.Context, cutoff time.Time, batch, maxCarts int) (carts, items int64, err error) {
	for ctx.Err() == nil {
		// The last batch of a pass is cut to what the cap leaves, so the cap is exact.
		size := int64(batch)
		if left := int64(maxCarts) - carts; left < size {
			size = left
		}
		c, i, batchErr := r.pruneBatch(ctx, cutoff.UTC(), int(size))
		carts, items = carts+c, items+i
		if batchErr != nil || c < size || carts >= int64(maxCarts) {
			return carts, items, batchErr
		}
	}
	return carts, items, ctx.Err()
}

func (r *Retention) pruneBatch(ctx context.Context, cutoff time.Time, batch int) (carts, items int64, err error) {
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", systemUser).Error; err != nil {
			return err
		}
		var ids []string
		if err := tx.Raw(`SELECT id FROM carts
			WHERE GREATEST(valid_for_end, updated_at, created_at) < ?
			ORDER BY id LIMIT ? FOR UPDATE SKIP LOCKED`, cutoff, batch).Scan(&ids).Error; err != nil || len(ids) == 0 {
			return err
		}
		res := tx.Where("cart_id IN ?", ids).Delete(&CartItemTable{})
		if res.Error != nil {
			return res.Error
		}
		items = res.RowsAffected
		res = tx.Where("id IN ?", ids).Delete(&CartTable{})
		carts = res.RowsAffected
		return res.Error
	})
	if err != nil {
		return 0, 0, err
	}
	return carts, items, nil
}

// PruneLedger deletes the erased_customers rows older than the retention and returns how many went.
func (r *Retention) PruneLedger(ctx context.Context, retention time.Duration) (int64, error) {
	res := r.db.WithContext(ctx).Exec(erasure.LedgerPruneSQL, erasure.IntervalArg(retention))
	return res.RowsAffected, res.Error
}
