package postgres

import (
	"context"
	"log/slog"
	"time"

	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/services/party-management/internal/domain"
)

// externalDeletedCountKey is the count, in the confirmation of an erase that had external attachment
// objects, of the objects the store deleted. The confirmation also carries externalCountKey, the
// objects still left, which is always 0 there: the confirmation waits for the last deletion.
const externalDeletedCountKey = "external_attachments_deleted"

// Backoff of a failed deletion: the first retry comes after attachmentBackoffBase, each failure
// doubles the wait, and the wait never exceeds attachmentBackoffMax. A deletion is retried for as
// long as it fails: it is never dropped (the erase stays pending and the 72 hour alert of the
// completion ledger is what tells the operator).
const (
	attachmentBackoffBase = time.Minute
	attachmentBackoffMax  = time.Hour
	// attachmentDeleteTimeout bounds one call to the store; the adapter enforces it through the context.
	attachmentDeleteTimeout = 30 * time.Second
	// attachmentBatchTxTimeout bounds one claimed batch (the transaction holding the row locks).
	attachmentBatchTxTimeout = 5 * time.Minute
)

// attachmentBackoff is the wait after the attempts-th failed attempt (1 for the first failure).
func attachmentBackoff(attempts int) time.Duration {
	d := attachmentBackoffBase
	for i := 1; i < attempts && d < attachmentBackoffMax; i++ {
		d *= 2
	}
	return min(d, attachmentBackoffMax)
}

// queueExternalObjects, in the erase transaction and before the attachment rows go, queues the
// person's attachments that live in an external store (ref_type other than Internal) for deletion
// and records how many in the result. The references are not logged: the queue holds them until the
// store has deleted the object, and the row then loses the reference.
func queueExternalObjects(tx *gorm.DB, id, ref string, res *domain.ErasureResult) error {
	ins := tx.Exec(`INSERT INTO attachment_deletions (id, customer_ref, ref_type, ref_id)
		SELECT gen_random_uuid()::text, ?, ref_type, ref_id FROM party_attachments
		WHERE owner_id = ? AND ref_type <> 'Internal' AND ref_id <> ''`, ref, id)
	if ins.Error != nil {
		return ins.Error
	}
	if ins.RowsAffected > 0 {
		res.Counts[externalCountKey] = ins.RowsAffected
	}
	return nil
}

// externalDeletionsPending reports whether objects of the person are still to be deleted.
func externalDeletionsPending(tx *gorm.DB, ref string) (bool, error) {
	var n int64
	err := tx.Raw(`SELECT count(*) FROM attachment_deletions WHERE customer_ref = ? AND deleted_at IS NULL`, ref).Scan(&n).Error
	return n > 0, err
}

// AttachmentDeleter deletes the external attachment objects of erased persons through the port and
// confirms an erase once its last object is gone.
type AttachmentDeleter struct {
	db    *gorm.DB
	store domain.AttachmentStore
	now   func() time.Time
}

// NewAttachmentDeleter builds the deleter over the store port.
func NewAttachmentDeleter(db *gorm.DB, store domain.AttachmentStore) *AttachmentDeleter {
	return &AttachmentDeleter{db: db, store: store, now: time.Now}
}

type deletionRow struct {
	ID          string
	CustomerRef string
	RefType     string
	RefID       string
	Attempts    int
}

// Process claims up to limit due deletions (FOR UPDATE SKIP LOCKED, so replicas take disjoint
// rows), deletes each object through the store and records the outcome: a deleted object loses its
// reference, a failed one is rescheduled with backoff. It then confirms every erase whose objects
// are all deleted. It returns the number of deletions that succeeded and that failed in this call.
func (d *AttachmentDeleter) Process(ctx context.Context, limit int) (deleted, failed int, err error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	txCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), attachmentBatchTxTimeout)
	defer cancel()
	err = d.db.WithContext(txCtx).Transaction(func(tx *gorm.DB) error {
		var rows []deletionRow
		if err := tx.Raw(`SELECT id, customer_ref, ref_type, ref_id, attempts FROM attachment_deletions
			WHERE deleted_at IS NULL AND next_attempt_at <= now()
			ORDER BY next_attempt_at, id LIMIT ? FOR UPDATE SKIP LOCKED`, limit).Scan(&rows).Error; err != nil {
			return err
		}
		for _, row := range rows {
			if ctx.Err() != nil {
				return nil
			}
			ok, err := d.deleteOne(ctx, tx, row)
			if err != nil {
				return err
			}
			if ok {
				deleted++
			} else {
				failed++
			}
		}
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	if ctx.Err() != nil {
		// Shutting down: the confirmations wait for the next pass (the rows are committed).
		return deleted, failed, nil
	}
	return deleted, failed, d.confirmCompleted(ctx)
}

// deleteOne asks the store to delete one object and records the answer in tx; it reports whether the
// object is deleted. The error is a failure to record the answer, which aborts the batch (the store
// is asked again, and the deletion is idempotent).
func (d *AttachmentDeleter) deleteOne(ctx context.Context, tx *gorm.DB, row deletionRow) (bool, error) {
	callCtx, cancel := context.WithTimeout(ctx, attachmentDeleteTimeout)
	defer cancel()
	if err := d.store.Delete(callCtx, domain.AttachmentObject{RefType: row.RefType, RefID: row.RefID}); err != nil {
		attempts := row.Attempts + 1
		wait := attachmentBackoff(attempts)
		// The line names the erasure by its hash and the object by the row id, never the reference.
		slog.Warn("external attachment object not deleted, will retry", "customerRef", row.CustomerRef,
			"deletion", row.ID, "attempts", attempts, "retryIn", wait.String(), "error", err)
		return false, tx.Exec(`UPDATE attachment_deletions SET attempts = ?, next_attempt_at = now() + make_interval(secs => ?) WHERE id = ?`,
			attempts, wait.Seconds(), row.ID).Error
	}
	return true, tx.Exec(`UPDATE attachment_deletions SET deleted_at = now(), ref_id = NULL, attempts = attempts + 1 WHERE id = ?`, row.ID).Error
}

// confirmCompleted writes the confirmation of every erase whose objects are all deleted, and removes
// the rows of that erase. It runs after the batch's transaction has committed, so that a replica
// that deleted the last object sees the rows another replica deleted. Each erase is its own
// transaction under the lock of the person's erase, and is checked again under the lock, so two
// replicas never confirm the same erase twice.
func (d *AttachmentDeleter) confirmCompleted(ctx context.Context) error {
	var refs []string
	if err := d.db.WithContext(ctx).Raw(`SELECT customer_ref FROM attachment_deletions GROUP BY customer_ref
		HAVING bool_and(deleted_at IS NOT NULL) ORDER BY customer_ref`).Scan(&refs).Error; err != nil {
		return err
	}
	for _, ref := range refs {
		if err := d.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error { return d.confirmOne(tx, ref) }); err != nil {
			return err
		}
	}
	return nil
}

// confirmOne confirms one erase under the lock of the person, when every object is deleted.
func (d *AttachmentDeleter) confirmOne(tx *gorm.DB, ref string) error {
	if err := lockPerson(tx, ref); err != nil {
		return err
	}
	var cnt struct{ N, Left int64 }
	if err := tx.Raw(`SELECT count(*) AS n, count(*) FILTER (WHERE deleted_at IS NULL) AS "left" FROM attachment_deletions WHERE customer_ref = ?`, ref).
		Scan(&cnt).Error; err != nil {
		return err
	}
	n := cnt.N
	if n == 0 || cnt.Left > 0 {
		return nil // another replica confirmed it, or an object is left.
	}
	c := erasure.Confirmation{CustomerRef: ref, Service: serviceName, Outcome: erasure.OutcomeErased, ErasedAt: d.now().UTC(),
		Counts: map[string]int64{externalDeletedCountKey: n, externalCountKey: 0}}
	if err := storeConfirmation(tx, c); err != nil {
		return err
	}
	return tx.Exec(`DELETE FROM attachment_deletions WHERE customer_ref = ?`, ref).Error
}
