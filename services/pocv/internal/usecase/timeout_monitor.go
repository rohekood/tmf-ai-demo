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
	// DefaultCompensationMaxAttempts is how many times the monitor re-sends the
	// inventory release of a COMPENSATING saga before it marks the saga FAILED.
	DefaultCompensationMaxAttempts = 3

	// timeoutBatch bounds the sagas handled per tick; the rest wait for the next.
	timeoutBatch = 100
)

// TimeoutMonitor moves sagas that have waited for a provider reply for longer
// than the timeout to TIMED_OUT and queues their compensation, so a lost reply
// no longer leaves a saga (and its cart) stuck forever.
//
// A COMPENSATING saga whose release confirmation (evt.inventory.resource.released)
// never arrives is handled the same way, except that the release is re-sent: each
// timeout bumps compensation_attempts and updated_at (so the next attempt waits a
// full timeout again) until maxAttempts re-sends were made, then the saga is
// marked FAILED, which frees the cart's active slot.
//
// With WithReviewSLA it also applies the credit referral review SLA to HELD sagas (ReviewTick).
//
// It is safe to run on several replicas and to tick repeatedly: each saga is
// re-read under SELECT ... FOR UPDATE and only transitioned while it is still
// pending and still stale, so the replica that loses the race sees TIMED_OUT
// and does nothing.
type TimeoutMonitor struct {
	repo     ports.SagaRepository
	tm       ports.TransactionManager
	timeout  time.Duration
	interval time.Duration
	now      func() time.Time

	maxAttempts int
	sla         *ReviewSLA // the review SLA of HELD sagas; nil: HELD sagas are left alone
}

// TimeoutOption customises a TimeoutMonitor.
type TimeoutOption func(*TimeoutMonitor)

// WithCompensationMaxAttempts sets how many times the release of a COMPENSATING
// saga is re-sent before the saga is marked FAILED; non-positive values keep
// DefaultCompensationMaxAttempts.
func WithCompensationMaxAttempts(n int) TimeoutOption {
	return func(m *TimeoutMonitor) {
		if n > 0 {
			m.maxAttempts = n
		}
	}
}

// NewTimeoutMonitor builds a monitor. now is the injected clock (time.Now in
// production); non-positive durations fall back to the defaults.
func NewTimeoutMonitor(repo ports.SagaRepository, tm ports.TransactionManager, timeout, interval time.Duration, now func() time.Time, opts ...TimeoutOption) *TimeoutMonitor {
	if timeout <= 0 {
		timeout = DefaultSagaTimeout
	}
	if interval <= 0 {
		interval = DefaultTimeoutInterval
	}
	m := &TimeoutMonitor{repo: repo, tm: tm, timeout: timeout, interval: interval, now: now, maxAttempts: DefaultCompensationMaxAttempts}
	for _, opt := range opts {
		opt(m)
	}
	return m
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
				slog.InfoContext(ctx, "Stale sagas handled", "count", n)
			}
			if r, e, err := m.ReviewTick(ctx); err != nil {
				slog.ErrorContext(ctx, "Credit review SLA tick failed", "error", err)
			} else if r+e > 0 {
				slog.InfoContext(ctx, "Held credit reviews handled", "reminded", r, "expired", e)
			}
		}
	}
}

// Tick handles every pending or COMPENSATING saga older than the timeout (times
// it out, re-sends its release or fails it) and returns how many this call acted
// on. A saga that fails is logged and skipped, the first error is returned after
// the rest were tried.
func (m *TimeoutMonitor) Tick(ctx context.Context) (int, error) {
	cutoff := m.now().Add(-m.timeout)
	ids, err := m.repo.ListStalePendingIDs(ctx, domain.MonitoredStatuses(), cutoff, timeoutBatch)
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

// timeOut handles one saga under a row lock, re-checking that it is still
// monitored and stale (a reply or another replica may have got there first).
func (m *TimeoutMonitor) timeOut(ctx context.Context, id string, cutoff time.Time) (bool, error) {
	done := false
	err := m.tm.Run(ctx, func(ctx context.Context) error {
		saga, err := m.repo.GetForUpdate(ctx, id)
		if err != nil || saga == nil || !saga.UpdatedAt.Before(cutoff) {
			return err
		}
		if saga.Status == domain.SagaStatusCompensating {
			if err := m.compensationTimeout(ctx, saga); err != nil {
				return err
			}
			done = true
			return nil
		}
		if !saga.Status.IsPending() {
			return nil
		}

		saga.Status = domain.SagaStatusTimedOut
		saga.UpdatedAt = m.now().UTC()

		// Compensation: release the inventory. Whether the reservation happened is
		// unknown while the reply is missing, so the release is sent for every step;
		// it is a no-op for the provider if nothing was reserved. A success that
		// arrives later (an order created, a payment authorised) is compensated when
		// that reply is handled (cmd.order.management.cancel, cmd.payment.void).
		cmdJSON, _ := json.Marshal(map[string]any{"sagaId": saga.ID, "reason": compensationReasonSagaTimedOut})
		events := []domain.OutboxEvent{
			newOutboxEvent(ctx, rabbitmq.CmdInventoryResourceRelease, cmdJSON, saga.UserID),
		}
		// A saga that timed out once the authorize command was issued (PAYMENT, or
		// ORDER_CREATION where the authorisation is known to exist) may hold an
		// authorisation no later reply will ever report: void it with the release,
		// same payload as the late-authorisation void. Billing answers not_authorized
		// if the authorize has not landed (a late reply then voids it) and
		// already_voided for a second void, so both orders are harmless.
		if holdsPaymentAuthorization(saga.CurrentStep) {
			events = append(events, voidTimedOutPayment(ctx, saga))
		}
		events = append(events, statusEvent(ctx, saga))
		// The order of a saga resumed from a held credit review exists already: cancel it.
		events = append(events, cancelOrderIfAny(ctx, saga, compensationReasonSagaTimedOut)...)
		if err := m.repo.Update(ctx, saga, events); err != nil {
			return err
		}
		done = true
		return nil
	})
	return done, err
}

// compensationTimeout handles a COMPENSATING saga whose release confirmation did
// not arrive within the timeout (saga is locked and stale). While fewer than
// maxAttempts re-sends were made it queues cmd.inventory.resource.release again
// (idempotent for the provider) and bumps compensation_attempts and updated_at in
// the same transaction, so the next attempt waits a full timeout. At the limit the
// saga is marked FAILED and a status event (with the failure reason, if the history has one) published so the cart slot is freed
// and the UI shows it.
func (m *TimeoutMonitor) compensationTimeout(ctx context.Context, saga *domain.SagaInstance) error {
	saga.UpdatedAt = m.now().UTC()
	if saga.CompensationAttempts >= m.maxAttempts {
		saga.Status = domain.SagaStatusFailed
		slog.ErrorContext(ctx, "Compensation timed out; saga failed, inventory release unconfirmed",
			"sagaId", saga.ID, "cartId", saga.CartID, "userId", saga.UserID,
			"reason", "CompensationTimedOut", "attempts", saga.CompensationAttempts)
		// The FAILED event carries the reason the compensation was started for, as
		// HandleInventoryReleased does.
		return m.repo.Update(ctx, saga, []domain.OutboxEvent{statusEvent(ctx, saga, failedWithReason(saga)...)})
	}
	saga.CompensationAttempts++
	cmdJSON, _ := json.Marshal(map[string]any{"sagaId": saga.ID, "reason": "CompensationRetry", "attempt": saga.CompensationAttempts})
	slog.WarnContext(ctx, "Release confirmation missing; re-sending release",
		"sagaId", saga.ID, "attempt", saga.CompensationAttempts, "maxAttempts", m.maxAttempts)
	return m.repo.Update(ctx, saga, []domain.OutboxEvent{
		newOutboxEvent(ctx, rabbitmq.CmdInventoryResourceRelease, cmdJSON, saga.UserID),
	})
}

// holdsPaymentAuthorization reports whether a saga that timed out in step may
// hold a payment authorisation: PAYMENT (the authorize was issued, its reply is
// missing or still to come) and ORDER_CREATION (the authorisation was confirmed
// when the saga entered the step). Earlier steps never issued an authorize.
func holdsPaymentAuthorization(step domain.SagaStep) bool {
	return step == domain.StepPayment || step == domain.StepOrderCreation
}
