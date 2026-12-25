package worker

import (
	"context"
	"time"
)

// ProcessEvents runs one outbox polling pass (test-only export).
func (w *OutboxWorker) ProcessEvents(ctx context.Context) { w.processEvents(ctx) }

// SetClock replaces the clock of the held-warning rate limit (test-only export).
func (w *OutboxWorker) SetClock(now func() time.Time) { w.now = now }
