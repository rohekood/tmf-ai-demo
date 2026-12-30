package worker

import (
	"context"
	"time"
)

// ProcessBatch exposes one polling iteration so tests need not wait for the ticker.
func (w *OutboxWorker) ProcessBatch(ctx context.Context) { w.processBatch(ctx) }

// SetRetryPolicy overrides the retry cap and backoff.
func (w *OutboxWorker) SetRetryPolicy(max int, backoff func(int) time.Duration) {
	w.maxAttempts, w.backoff = max, backoff
}

// SetPollInterval overrides how often Start polls.
func (w *OutboxWorker) SetPollInterval(d time.Duration) { w.pollInterval = d }

// RetryBackoff exposes the default backoff schedule.
func RetryBackoff(attempts int) time.Duration { return retryBackoff(attempts) }

// ReportDead exposes one dead-event report.
func (w *OutboxWorker) ReportDead(ctx context.Context) { w.reportDead(ctx) }

// SetDeadReportInterval overrides how often Start reports DEAD events.
func (w *OutboxWorker) SetDeadReportInterval(d time.Duration) { w.deadReportInterval = d }
