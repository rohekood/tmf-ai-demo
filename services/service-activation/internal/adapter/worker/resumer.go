package worker

import (
	"context"
	"log/slog"
	"time"

	"tmf/services/service-activation/internal/core/ports"
)

// resumeBatch is how many stale activations and deactivations one run takes up.
const resumeBatch = 50

// RunResumer finishes the commands the consumer gave up on while the network was unavailable. The
// consumer retries a command a few times within seconds and then dead-letters it, which would leave
// its activation requested for good; every interval this picks up the ones still requested after
// staleAfter and handles them again, until they get a result or the use case's retry budget is
// used up and they fail. It returns when ctx ends.
func RunResumer(ctx context.Context, uc ports.Resumer, interval, staleAfter time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n, err := uc.Resume(ctx, time.Now().UTC().Add(-staleAfter), resumeBatch)
			if err != nil {
				slog.ErrorContext(ctx, "failed to look for commands to resume", "error", err)
			} else if n > 0 {
				slog.InfoContext(ctx, "resumed commands the consumer had given up on", "resumed", n)
			}
		}
	}
}
