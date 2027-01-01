package repository

import (
	"context"
	"fmt"
	"strings"

	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/core/ports"
)

// Eraser removes one address, and what the service stored about it, on an operator's say-so.
type Eraser struct{ db *gorm.DB }

var _ ports.Eraser = (*Eraser)(nil)

// NewEraser returns the eraser over db.
func NewEraser(db *gorm.DB) *Eraser { return &Eraser{db: db} }

// Erase deletes, in one transaction, the register row of the address id (whether or not it has
// expired: the pruner may not have reached it), the stored validations that name it (their
// address_id, or the same typed address) and the stored checks that have an item with the same
// typed address (the whole check: a check is a record of its own and is pruned whole too), and
// redacts the audit copies of every row it deleted (audit.redact_subjects, migration 000009: the
// address, the validation and the check by id, the items of a check by check_id). Nothing left
// means nothing to delete: the result is zero and the call changes nothing, so it is idempotent.
// The typed address is only known while the register row exists; without it the validations that
// carry the id are still deleted, the ones that carry only the typed address wait for their
// retention. An id that is not an address id deletes nothing.
func (e *Eraser) Erase(ctx context.Context, id string) (domain.Erased, error) {
	var out domain.Erased
	if !domain.IsAddressID(id) {
		return out, nil
	}
	err := withAuditUser(ctx, e.db, func(tx *gorm.DB) error {
		var rows []AddressTable
		if err := tx.Raw(`DELETE FROM addresses WHERE id = ? RETURNING street, number, city, zip, country`, id).Scan(&rows).Error; err != nil {
			return err
		}
		out.Addresses = len(rows)
		subjects := []string{}
		if len(rows) == 1 {
			subjects = append(subjects, id)
		}
		var validations, checks []string
		if len(rows) == 1 {
			a := rows[0]
			if err := tx.Raw(`DELETE FROM address_validations WHERE address_id = ?
					OR (street = ? AND number = ? AND city = ? AND zip = ? AND country = ?) RETURNING id`,
				id, a.Street, a.Number, a.City, a.Zip, a.Country).Scan(&validations).Error; err != nil {
				return err
			}
			if err := tx.Raw(`DELETE FROM service_qualification_checks WHERE id IN (
					SELECT check_id FROM service_qualification_items
					WHERE street = ? AND number = ? AND city = ? AND zip = ? AND country = ?) RETURNING id`,
				a.Street, a.Number, a.City, a.Zip, a.Country).Scan(&checks).Error; err != nil {
				return err
			}
		} else if err := tx.Raw(`DELETE FROM address_validations WHERE address_id = ? RETURNING id`, id).Scan(&validations).Error; err != nil {
			return err
		}
		out.Validations, out.Checks = len(validations), len(checks)
		subjects = append(append(subjects, validations...), checks...)
		if len(subjects) == 0 {
			return nil
		}
		// After the data changes: the audit trigger has copied the deleted rows by now.
		tombstones := make([]string, len(subjects))
		for i := range subjects {
			tombstones[i] = erasure.NewTombstoneID()
		}
		return tx.Raw(auditRedactBatchSQL, strings.Join(subjects, ","), strings.Join(tombstones, ",")).Scan(new(int64)).Error
	})
	if err != nil {
		return domain.Erased{}, fmt.Errorf("db erase address failed: %w", err)
	}
	return out, nil
}
