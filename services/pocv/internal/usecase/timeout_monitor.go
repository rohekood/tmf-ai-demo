package usecase

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/core/domain"
	"tmf/services/pocv/internal/core/ports"
)

const (
	// DefaultSagaTimeout is how long a saga may wait for a provider reply before
	// the monitor gives up on it (docs/design/04 section 6).
	DefaultSagaTimeout = 5 * time.Minute
	// DefaultTimeoutInterval is how often the monitor looks for stale sagas.
	DefaultTimeoutInterval = 30 * time.Second

	// timeoutBatch bounds the sagas handled per tick; the rest wait for the next.
	timeoutBatch = 100
)

// TimeoutMonitor moves sagas that have waited for a provider reply for longer
// than the timeout to TIMED_OUT and queues their compensation, so a lost reply
// no longer leaves a saga (and its cart) stuck forever.
//
// It is safe to run on several replicas and to tick repeatedly: each saga is
// re-read under SELECT ... FOR UPDATE and only transitioned while it is still
// pending and still stale, so the replica that loses the race sees TIMED_OUT
// and does nothing.
type TimeoutMonitor struct {
	repo     ports.SagaRepository
	timeout  time.Duration
	interval time.Duration
	now      func() time.Time
}

// NewTimeoutMonitor builds a monitor. now is the injected clock (time.Now in
// production); non-positive durations fall back to the defaults.
func NewTimeoutMonitor(repo ports.SagaRepository, timeout, interval time.Duration, now func() time.Time) *TimeoutMonitor {
	if timeout <= 0 {
		timeout = DefaultSagaTimeout
	}
	if interval <= 0 {
		interval = DefaultTimeoutInterval
	}
	return &TimeoutMonitor{repo: repo, timeout: timeout, interval: interval, now: now}
}

// Run ticks every interval until ctx is cancelled.
func (m *TimeoutMonitor) Run(ctx context.Context) {
	ticker := time.NewTicker(m.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if n, err := m.Tick(ctx); err != nil {
				slog.ErrorContext(ctx, "Saga timeout tick failed", "error", err)
			} else if n > 0 {
				slog.InfoContext(ctx, "Sagas timed out", "count", n)
			}
		}
	}
}

// Tick times out every pending saga older than the timeout and returns how many
// this call transitioned. A saga that fails is logged and skipped, the first
// error is returned after the rest were tried.
func (m *TimeoutMonitor) Tick(ctx context.Context) (int, error) {
	cutoff := m.now().Add(-m.timeout)
	ids, err := m.repo.ListStalePendingIDs(ctx, domain.PendingStatuses(), cutoff, timeoutBatch)
	if err != nil {
		return 0, err
	}
	timedOut := 0
	var firstErr error
	for _, id := range ids {
		done, err := m.timeOut(ctx, id, cutoff)
		if err != nil {
			slog.ErrorContext(ctx, "Failed to time out saga", "sagaId", id, "error", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if done {
			timedOut++
		}
	}
	return timedOut, firstErr
}

// timeOut transitions one saga under a row lock, re-checking that it is still
// pending and stale (a reply or another replica may have got there first).
func (m *TimeoutMonitor) timeOut(ctx context.Context, id string, cutoff time.Time) (bool, error) {
	done := false
	err := m.repo.InTx(ctx, func(ctx context.Context) error {
		saga, err := m.repo.GetForUpdate(ctx, id)
		if err != nil || saga == nil || !saga.Status.IsPending() || !saga.UpdatedAt.Before(cutoff) {
			return err
		}

		saga.Status = domain.SagaStatusTimedOut
		saga.UpdatedAt = m.now().UTC()

		// Compensation: release the inventory. Whether the reservation happened is
		// unknown while the reply is missing, so the release is sent for every step;
		// it is a no-op for the provider if nothing was reserved. Payment has no
		// void command yet (only an authorize command exists), so the release is the
		// one compensating command available.
		cmdJSON, _ := json.Marshal(map[string]any{"sagaId": saga.ID, "reason": "SagaTimedOut"})
		events := []domain.OutboxEvent{
			newOutboxEvent(rabbitmq.CmdInventoryResourceRelease, cmdJSON, saga.UserID),
			statusEvent(saga),
		}
		if err := m.repo.Update(ctx, saga, events); err != nil {
			return err
		}
		done = true
		return nil
	})
	return done, err
}
