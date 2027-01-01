package repository

import (
	"context"
	"fmt"

	"gorm.io/gorm"

	"tmf/pkg/audituser"
	"tmf/pkg/erasure"
	"tmf/services/credit-check/internal/core/domain"
	"tmf/services/credit-check/internal/core/ports"
)

// systemUser is the audit identity of the erase and of the retention job, never the user behind
// the event (PERSONAL_DATA.md 4.8).
var systemUser = audituser.SystemUser("credit-check")

type erasureRepo struct {
	db   *gorm.DB
	keys *erasure.Keys
}

// NewErasureStore returns the PostgreSQL erase of a customer's data and the retention job's store.
// keys turn a customer id into the customer_ref of the tombstone ledger (PERSONAL_DATA.md 4.5).
func NewErasureStore(db *gorm.DB, keys *erasure.Keys) interface {
	ports.ErasureStore
	ports.RetentionStore
} {
	return &erasureRepo{db: db, keys: keys}
}

// lockCustomer serialises, for the transaction, everything that writes the data of one customer
// against that customer's erase: the erase takes the same lock before it writes the ledger, so a
// write either commits first (and the erase removes it) or sees the ledger and writes nothing.
func lockCustomer(tx *gorm.DB, ref string) error {
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", ref).Error
}

// actAsSystem attributes the statements that follow, in the transaction, to the system user.
func actAsSystem(tx *gorm.DB) error {
	return tx.Exec("SELECT set_config('app.current_user', ?, true)", systemUser).Error
}

// ledgerInsertSQL records the erase with its outcome; a rerun does nothing (erasure.LedgerInsertSQL
// plus the outcome column of migration 000012, so a redelivery reports the first outcome).
const ledgerInsertSQL = `INSERT INTO erased_customers (customer_ref, outcome) VALUES (?, ?) ON CONFLICT (customer_ref) DO NOTHING`

// ledgerOutcome reads the ledger row of the customer: whether it exists and, for a row written
// before migration 000012, an empty outcome.
func ledgerOutcome(tx *gorm.DB, ref string) (found bool, outcome erasure.Outcome, err error) {
	var rows []struct{ Outcome *string }
	if err := tx.Raw("SELECT outcome FROM erased_customers WHERE customer_ref = ?", ref).Scan(&rows).Error; err != nil {
		return false, "", err
	}
	if len(rows) == 0 {
		return false, "", nil
	}
	if rows[0].Outcome == nil {
		return true, "", nil
	}
	return true, erasure.Outcome(*rows[0].Outcome), nil
}

// customerErased reports whether the tombstone ledger holds the customer (4.5).
func customerErased(tx *gorm.DB, ref string) (bool, error) {
	var erased bool
	err := tx.Raw(erasure.LedgerCheckSQL, ref).Scan(&erased).Error
	return erased, err
}

// EraseCustomer implements ports.ErasureStore, PERSONAL_DATA.md 4.3, 4.6 and 4.7: the exemptions go
// (no legal duty, free-text reason); the history goes unless there are open arrears or a recent
// default, in which case the row is kept under the customer id and restricted (the tenure date is
// dropped, the row is marked with the time of the request and is no longer updated from the customer
// events); then the audit rows are redacted (after the data change, because the audit trigger copies
// the old row on UPDATE) and the ledger gets the customer. The service has no outbox, so there is
// nothing to scrub (4.9).
func (r *erasureRepo) EraseCustomer(ctx context.Context, customerID string) (domain.ErasureResult, error) {
	// One canonical form of the id for the ledger ref and every statement: the rows and the audit
	// copies hold the id in that form (migration 000007), so an id in another form matches neither.
	customerID = domain.CanonicalCustomerID(customerID)
	ref := r.keys.CustomerRef(customerID)
	tombstone := erasure.NewTombstoneID()
	var res domain.ErasureResult
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := actAsSystem(tx); err != nil {
			return err
		}
		if err := lockCustomer(tx, ref); err != nil {
			return err
		}
		// Under the lock: a customer already in the ledger keeps the outcome of the first erase.
		ledgered, first, err := ledgerOutcome(tx, ref)
		if err != nil {
			return err
		}
		ex := tx.Exec("DELETE FROM credit_exemptions WHERE customer_id = ?", customerID)
		if ex.Error != nil {
			return ex.Error
		}
		res.Exemptions = ex.RowsAffected
		del := tx.Exec(`DELETE FROM credit_history WHERE customer_id = ? AND erasure_requested_at IS NULL
			AND arrears_amount = 0 AND defaults_last_24_months = 0`, customerID)
		if del.Error != nil {
			return del.Error
		}
		res.HistoryDeleted = del.RowsAffected
		// What is left has open arrears or a recent default: restrict it. A row restricted by an
		// earlier run keeps its first request time, so a redelivery does not restart the retention clock.
		if err := tx.Exec(`UPDATE credit_history SET erasure_requested_at = now(), customer_since = NULL, updated_at = now()
			WHERE customer_id = ? AND erasure_requested_at IS NULL`, customerID).Error; err != nil {
			return err
		}
		if err := tx.Raw("SELECT count(*) FROM credit_history WHERE customer_id = ?", customerID).Scan(&res.HistoryRetained).Error; err != nil {
			return err
		}
		if err := tx.Raw(erasure.AuditRedactSQL, customerID, tombstone).Scan(&res.AuditRows).Error; err != nil {
			return err
		}
		res.Outcome = res.RunOutcome()
		if ledgered {
			// A redelivery (a lost confirmation): the rows of this run say nothing_found for a
			// history the first delivery deleted. A row from before migration 000012 has no
			// outcome; this run's is then the best there is, and it is not written back.
			if first != "" {
				res.Outcome = first
			}
			return nil
		}
		return tx.Exec(ledgerInsertSQL, ref, res.Outcome).Error
	})
	if err != nil {
		return domain.ErasureResult{}, fmt.Errorf("db erase customer failed: %w", err)
	}
	return res, nil
}

// PurgeRestricted implements ports.RetentionStore. A restricted row is deleted when nothing
// justifies keeping it (no open arrears and no recent default) or the retention period after the
// request has passed; the audit rows of the delete are redacted in the same transaction.
func (r *erasureRepo) PurgeRestricted(ctx context.Context, retentionMonths int) (int64, error) {
	var ids []string
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := actAsSystem(tx); err != nil {
			return err
		}
		if err := tx.Raw(`DELETE FROM credit_history WHERE erasure_requested_at IS NOT NULL
			AND ((arrears_amount = 0 AND defaults_last_24_months = 0)
			     OR erasure_requested_at + make_interval(months => ?) <= now())
			RETURNING customer_id`, retentionMonths).Scan(&ids).Error; err != nil {
			return err
		}
		for _, id := range ids {
			if err := tx.Raw(erasure.AuditRedactSQL, id, erasure.NewTombstoneID()).Scan(new(int64)).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("db purge restricted history failed: %w", err)
	}
	return int64(len(ids)), nil
}
