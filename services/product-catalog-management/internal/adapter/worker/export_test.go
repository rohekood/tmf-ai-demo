package worker

import "context"

// ProcessBatch exposes one polling iteration so tests need not wait for the ticker.
func (w *OutboxWorker) ProcessBatch(ctx context.Context) { w.processBatch(ctx) }
