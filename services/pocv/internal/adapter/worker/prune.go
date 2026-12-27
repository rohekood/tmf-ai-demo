package worker

import (
	"context"
	"time"

	"tmf/services/pocv/internal/adapter/repository"
)

// PruneOutbox deletes the PUBLISHED outbox rows created before the cutoff and returns how many it
// removed; PENDING, FAILED, DEAD and SKIPPED_STALE rows are never deleted (the last two are kept
// for an operator to inspect). It makes the worker the store of pkg/outbox's Pruner. Like the
// relay's writes it runs through RunAs as the system user and takes WriteTx.
func (w *OutboxWorker) PruneOutbox(ctx context.Context, before time.Time) (int64, error) {
	var removed int64
	err := w.tm.RunAs(ctx, repository.SystemUser, func(tctx context.Context) (err error) {
		removed, err = w.pruneOn(tctx, before)
		return err
	})
	if err != nil {
		return 0, err
	}
	return removed, nil
}

// pruneOn deletes on the transaction in ctx, through WriteTx (the delete is a write to an audited
// service's table, so it must not run on the bare connection).
func (w *OutboxWorker) pruneOn(ctx context.Context, before time.Time) (int64, error) {
	tx, err := repository.WriteTx(ctx)
	if err != nil {
		return 0, err
	}
	res := tx.Where("status = ? AND created_at < ?", repository.StatusPublished, before).
		Delete(&repository.OutboxEventModel{})
	return res.RowsAffected, res.Error
}
