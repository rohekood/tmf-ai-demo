package worker

import "context"

// ProcessEvents runs one outbox polling pass (test-only export).
func (w *OutboxWorker) ProcessEvents(ctx context.Context) { w.processEvents(ctx) }
