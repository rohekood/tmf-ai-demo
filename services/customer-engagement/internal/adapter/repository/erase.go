package repository

import (
	"context"
	"fmt"

	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/services/customer-engagement/internal/core/domain"
	"tmf/services/customer-engagement/internal/core/ports"
)

// Eraser erases a customer from the service's tables (docs/architecture/PERSONAL_DATA.md 4.6).
type Eraser struct {
	db   *gorm.DB
	keys *erasure.Keys
}

var _ ports.ErasureStore = (*Eraser)(nil)

// NewEraser returns the PostgreSQL erase of a customer's data. keys turn a customer id into the
// customer_ref of the tombstone ledger (PERSONAL_DATA.md 4.5).
func NewEraser(db *gorm.DB, keys *erasure.Keys) *Eraser { return &Eraser{db: db, keys: keys} }

// EraseCustomer is the whole erase of one customer in one transaction (4.3): the points ledger, the
// accruals, the account and the messages are deleted (D2, no legal duty: the points are
// forfeited), then the audit rows are redacted (after the data change, because the audit trigger
// copies the old row on DELETE) and the ledger gets the customer. The service has no outbox, so
// there is nothing to scrub (4.9) and the confirmation is published by the use case after the
// commit. The erase is idempotent: a second run finds nothing and still succeeds.
func (e *Eraser) EraseCustomer(ctx context.Context, customerID string) (domain.ErasureResult, error) {
	// One canonical form of the id for the ledger ref and every statement: the rows and the audit
	// copies hold the id in that form (migration 000008), so an id in another form matches neither.
	customerID = domain.CanonicalCustomerID(customerID)
	if err := erasure.ValidateCustomerID(customerID); err != nil {
		return domain.ErasureResult{}, err
	}
	ref := e.keys.CustomerRef(customerID)
	tombstone := erasure.NewTombstoneID()
	var res domain.ErasureResult
	err := e.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// The erase's own rows are the system's, never the user of the event (4.8): a self-service
		// deletion carries the customer's own id.
		if err := SetAuditUser(tx, SystemUser); err != nil {
			return err
		}
		if err := lockCustomer(tx, ref); err != nil {
			return err
		}
		for _, d := range []struct {
			table string
			rows  *int64
		}{
			{"loyalty_transactions", &res.Transactions},
			{"loyalty_accruals", &res.Accruals},
			{"loyalty_accounts", &res.Accounts},
			{"communication_messages", &res.Messages},
		} {
			del := tx.Exec("DELETE FROM "+d.table+" WHERE customer_id = ?", customerID)
			if del.Error != nil {
				return fmt.Errorf("delete %s: %w", d.table, del.Error)
			}
			*d.rows = del.RowsAffected
		}
		if err := tx.Raw(erasure.AuditRedactSQL, customerID, tombstone).Scan(&res.AuditRows).Error; err != nil {
			return fmt.Errorf("redact audit: %w", err)
		}
		if err := tx.Exec(erasure.LedgerInsertSQL, ref).Error; err != nil {
			return fmt.Errorf("write tombstone: %w", err)
		}
		return nil
	})
	if err != nil {
		return domain.ErasureResult{}, fmt.Errorf("db erase customer failed: %w", err)
	}
	return res, nil
}
