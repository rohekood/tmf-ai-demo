package worker

import (
	"context"
	"time"

	"tmf/services/product-catalog-management/internal/adapter/repository"
)

// PruneOutbox deletes the PUBLISHED outbox rows created before the cutoff and returns how many it
// removed; PENDING, FAILED and DEAD rows are never deleted. It makes the worker the store of
// pkg/outbox's Pruner.
func (w *OutboxWorker) PruneOutbox(ctx context.Context, before time.Time) (int64, error) {
	res := w.db.WithContext(ctx).Where("status = ? AND created_at < ?", repository.StatusPublished, before).
		Delete(&repository.OutboxEventModel{})
	return res.RowsAffected, res.Error
}
