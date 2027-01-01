package repository

import (
	"fmt"

	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/services/customer-engagement/internal/core/domain"
)

// Option configures the repository.
type Option func(*Repo)

// WithErasureKeys makes every write that could recreate a customer's data check the tombstone
// ledger first (docs/architecture/PERSONAL_DATA.md 4.5): a message or an accrual of an erased
// customer is not stored (domain.ErrCustomerErased). Without it no ledger is read (the erasure
// consumer is off).
func WithErasureKeys(keys *erasure.Keys) Option { return func(r *Repo) { r.keys = keys } }

// lockCustomer serialises, for the transaction, everything that writes data of one customer against
// that customer's erase: the erase takes the same lock before it writes the ledger, so a write
// either commits first (and the erase removes it) or sees the ledger and stores nothing.
func lockCustomer(tx *gorm.DB, ref string) error {
	if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", ref).Error; err != nil {
		return fmt.Errorf("lock customer: %w", err)
	}
	return nil
}

// guardWrite returns domain.ErrCustomerErased when the customer was erased (the tombstone ledger),
// holding the customer's lock until the end of the transaction. Without keys, or for a blank id,
// there is nothing to check.
func (r *Repo) guardWrite(tx *gorm.DB, customerID string) error {
	if r.keys == nil || customerID == "" {
		return nil
	}
	ref := r.keys.CustomerRef(domain.CanonicalCustomerID(customerID))
	if err := lockCustomer(tx, ref); err != nil {
		return err
	}
	var found bool
	if err := tx.Raw(erasure.LedgerCheckSQL, ref).Scan(&found).Error; err != nil {
		return fmt.Errorf("check erasure ledger: %w", err)
	}
	if found {
		return domain.ErrCustomerErased
	}
	return nil
}
