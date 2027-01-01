package repository

import (
	"context"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/services/geo-address/internal/core/ports"
)

var _ ports.Pruner = (*Records)(nil)

// RecordsOption configures a Records.
type RecordsOption func(*Records)

// WithRecordsRetention sets how long a validation or check is kept after it was made (default
// domain.RetentionDefault, the register's period: one setting, GEO_ADDRESS_RETENTION_DAYS).
func WithRecordsRetention(d time.Duration) RecordsOption { return func(r *Records) { r.retention = d } }

// WithRecordsPruneBatch sets how many validations, and how many checks, one pruning transaction
// deletes (default 200).
func WithRecordsPruneBatch(n int) RecordsOption { return func(r *Records) { r.batch = n } }

// Prune deletes the validations and the checks (their items cascade) made longer ago than the
// retention period, batch by batch, and returns how many it deleted in all. Unlike an address of
// the register, a stored answer is not "seen" again: it ages from the moment it was made
// (validation_date, effective_date). Each batch is one transaction that also redacts the audit
// copies of what it deleted (audit.redact_subjects, migration 000010), so no street or number is
// left behind. Replicas skip the rows another one has locked (FOR UPDATE SKIP LOCKED).
func (r *Records) Prune(ctx context.Context) (int64, error) {
	var total int64
	for _, t := range []struct{ name, table, date string }{
		{"validations", "address_validations", "validation_date"},
		{"checks", "service_qualification_checks", "effective_date"},
	} {
		for {
			n, err := r.pruneBatch(ctx, t.table, t.date)
			total += n
			if err != nil {
				return total, fmt.Errorf("db prune %s failed: %w", t.name, err)
			}
			if n < int64(r.batch) {
				break
			}
		}
	}
	return total, nil
}

// pruneBatch deletes and redacts one batch of table. The names are constants of Prune, never input.
func (r *Records) pruneBatch(ctx context.Context, table, dateColumn string) (int64, error) {
	var ids []string
	err := withAuditUser(ctx, r.db, func(tx *gorm.DB) error {
		if err := tx.Raw(`DELETE FROM `+table+` WHERE id IN (
				SELECT id FROM `+table+` WHERE `+dateColumn+` < now() - make_interval(secs => ?)
				ORDER BY `+dateColumn+` LIMIT ? FOR UPDATE SKIP LOCKED) RETURNING id`,
			r.retention.Seconds(), r.batch).Scan(&ids).Error; err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		// After the data change: the audit trigger has copied the deleted rows (and, for a check,
		// its cascaded items) by now. The items are found by their check_id, which is the id.
		tombstones := make([]string, len(ids))
		for i := range ids {
			tombstones[i] = erasure.NewTombstoneID()
		}
		return tx.Raw(auditRedactBatchSQL, strings.Join(ids, ","), strings.Join(tombstones, ",")).Scan(new(int64)).Error
	})
	if err != nil {
		return 0, err // the transaction rolled back: nothing was deleted
	}
	return int64(len(ids)), nil
}
