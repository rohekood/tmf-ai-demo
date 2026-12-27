package worker

import (
	"context"
	"time"

	"tmf/services/shopping-cart/internal/adapter/repository"
	"tmf/services/shopping-cart/internal/core/domain"
)

// PruneOutbox deletes the PUBLISHED outbox rows created before the cutoff and returns how many it
// removed; PENDING rows are never deleted. It makes the worker the store of pkg/outbox's Pruner.
// outbox_events has no audit trigger (migration 000002), so no audit user is set.
func (w *OutboxWorker) PruneOutbox(ctx context.Context, before time.Time) (int64, error) {
	res := w.db.WithContext(ctx).Where("status = ? AND created_at < ?", domain.OutboxStatusPublished, before).
		Delete(&repository.OutboxTable{})
	return res.RowsAffected, res.Error
}
