package privacy

import (
	"context"
	"log/slog"
	"time"
)

// DefaultRetryInterval is how often the worker looks for requests whose journal append or delete
// is still to run.
const DefaultRetryInterval = 30 * time.Second

// retryBatch bounds one pass; the rest is taken by the next one.
const retryBatch = 50

// RunPending is one pass of the durable retry (PERSONAL_DATA.md 4.11 item 2): every request still
// `committed` is driven to the delete, independent of the caller that recorded it. It returns how many
// requests it looked at and the first error, after trying all of them: one stuck request (an
// unreachable journal) never keeps the others from being erased.
func (s *Service) RunPending(ctx context.Context) (int, error) {
	pending, err := s.store.Runnable(ctx, retryBatch)
	if err != nil {
		return 0, err
	}
	var first error
	for _, req := range pending {
		if err := s.Process(ctx, req.RequestID); err != nil && first == nil {
			first = err
		}
	}
	return len(pending), first
}

// Worker runs RunPending every interval until ctx ends. A failed pass is logged and retried at the
// next tick; the request stays pending, which the gauge and the 72 hour alert report.
func (s *Service) Worker(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	slog.Info("starting erasure retry worker", "interval", interval)
	for {
		select {
		case <-ctx.Done():
			slog.Info("stopping erasure retry worker")
			return
		case <-ticker.C:
			if n, err := s.RunPending(ctx); err != nil {
				slog.Error("erasure retry pass failed", "requests", n, "error", err)
			}
		}
	}
}
