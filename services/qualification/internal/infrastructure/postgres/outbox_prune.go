package postgres

import (
	"context"
	"fmt"
	"time"

	"tmf/services/qualification/internal/core/domain"
)

// PruneOutbox deletes the PUBLISHED outbox rows created before the cutoff and returns how many it
// removed; PENDING and IN_FLIGHT rows are never deleted, however old. It makes the worker the
// store of pkg/outbox's Pruner. Like the worker's status writes it runs through RunAs as the
// system user.
func (w *OutboxWorker) PruneOutbox(ctx context.Context, before time.Time) (int64, error) {
	res, err := w.execAsSystem(ctx,
		`DELETE FROM outbox_events WHERE status = $1 AND created_at < $2`,
		domain.OutboxStatusPublished, before,
	)
	if err != nil {
		return 0, fmt.Errorf("prune published outbox rows: %w", err)
	}
	// RowsAffected cannot fail on the postgres driver.
	n, _ := res.RowsAffected()
	return n, nil
}
