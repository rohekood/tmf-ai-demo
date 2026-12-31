package repository

import (
	"context"
	"fmt"

	"gorm.io/gorm"

	"tmf/pkg/audituser"
	"tmf/pkg/erasure"
	"tmf/services/agreement/internal/core/domain"
	"tmf/services/agreement/internal/core/ports"
)

type erasureRepo struct {
	db   *gorm.DB
	keys *erasure.Keys
}

// NewErasureStore returns the PostgreSQL erase of a customer's data. keys turn a customer id into the
// customer_ref of the tombstone ledger (PERSONAL_DATA.md 4.5).
func NewErasureStore(db *gorm.DB, keys *erasure.Keys) ports.ErasureStore {
	return &erasureRepo{db: db, keys: keys}
}

// lockCustomer serialises, for the transaction, everything that writes the data of one customer
// against that customer's erase: the erase takes the same lock before it writes the ledger, so a
// write either commits first (and the erase removes it) or sees the ledger and writes nothing.
func lockCustomer(tx *gorm.DB, ref string) error {
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", ref).Error
}

// anonymiseSQL keeps the contract and drops the person (PERSONAL_DATA.md 4.6, D3): the customer link
// becomes the tombstone id ($1), the name and the saga id are replaced, and the items and terms are
// projected onto the keys the service writes (an item's id and offeringId, a term's id and
// description), so nothing else a document ever carried survives. The order, the validity, the
// signature state and its date stay: they are the signed record. $2 is the customer id.
const anonymiseSQL = `UPDATE agreements SET customer_id = $1, saga_id = '', name = $3,
	items = COALESCE((SELECT jsonb_agg(jsonb_strip_nulls(jsonb_build_object('id', e ->> 'id', 'offeringId', e ->> 'offeringId')))
	                  FROM jsonb_array_elements(items) AS e), '[]'::jsonb),
	terms = COALESCE((SELECT jsonb_agg(jsonb_strip_nulls(jsonb_build_object('id', e ->> 'id', 'description', e ->> 'description')))
	                  FROM jsonb_array_elements(terms) AS e), '[]'::jsonb)
	WHERE customer_id = $2`

// EraseCustomer implements ports.ErasureStore, PERSONAL_DATA.md 4.3, 4.6 and 4.7: the customer's
// agreements are anonymised in place (kept for the legal period); then the audit rows are redacted
// (after the data change, because the audit trigger copies the old row on UPDATE) and the ledger gets
// the customer. The service has no outbox, so there is nothing to scrub (4.9).
func (r *erasureRepo) EraseCustomer(ctx context.Context, customerID string) (domain.ErasureResult, error) {
	// One canonical form of the id for the ledger ref and every statement: the rows and the audit
	// copies hold the id in that form (migration 000006), so an id in another form matches neither.
	customerID = domain.CanonicalCustomerID(customerID)
	ref := r.keys.CustomerRef(customerID)
	tombstone := erasure.NewTombstoneID()
	var res domain.ErasureResult
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// The erase's own rows are the system's, never the user of the event (4.8).
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", audituser.SystemUser("agreement")).Error; err != nil {
			return err
		}
		if err := lockCustomer(tx, ref); err != nil {
			return err
		}
		upd := tx.Exec(anonymiseSQL, tombstone, customerID, domain.ErasedName)
		if upd.Error != nil {
			return upd.Error
		}
		res.Agreements = upd.RowsAffected
		if err := tx.Raw(erasure.AuditRedactSQL, customerID, tombstone).Scan(&res.AuditRows).Error; err != nil {
			return err
		}
		return tx.Exec(erasure.LedgerInsertSQL, ref).Error
	})
	if err != nil {
		return domain.ErasureResult{}, fmt.Errorf("db erase customer failed: %w", err)
	}
	return res, nil
}
