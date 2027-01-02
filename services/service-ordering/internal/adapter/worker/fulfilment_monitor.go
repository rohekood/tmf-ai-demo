package worker

import (
	"context"
	"log/slog"
	"time"

	"tmf/services/service-ordering/internal/core/ports"
)

// FulfilmentMonitor fails the service orders whose resource orders were never answered (the command
// was dead-lettered and not replayed, or the answer was lost) so they do not stay inProgress for
// good (docs/design/04_order_capture_saga.md s.6 is the model, services/service-ordering/docs/
// ARCHITECTURE.md s.9 the design). Any number of replicas may run it: the use case locks each
// order with SKIP LOCKED and re-checks it.
type FulfilmentMonitor struct {
	svc      ports.FulfilmentTimeout
	timeout  time.Duration
	interval time.Duration
	// installationTimeout is how long an order may wait for its installation visit (0: no limit).
	installationTimeout time.Duration
}

// WithInstallationTimeout makes the monitor also fail the orders that have waited for their
// installation visit for longer than d, once their activations passed.
func (m *FulfilmentMonitor) WithInstallationTimeout(d time.Duration) *FulfilmentMonitor {
	m.installationTimeout = d
	return m
}

// NewFulfilmentMonitor returns a monitor that fails orders older than timeout, looking every
// interval.
func NewFulfilmentMonitor(svc ports.FulfilmentTimeout, timeout, interval time.Duration) *FulfilmentMonitor {
	return &FulfilmentMonitor{svc: svc, timeout: timeout, interval: interval}
}

// Tick looks once, for orders that waited too long and for compensating deactivations nobody answered, and logs what it did.
func (m *FulfilmentMonitor) Tick(ctx context.Context) {
	n, err := m.svc.ExpireStale(ctx, m.timeout)
	if err != nil {
		slog.ErrorContext(ctx, "service order fulfilment timeout tick failed", "error", err)
	}
	if n > 0 {
		slog.InfoContext(ctx, "service orders timed out", "count", n)
	}
	if m.installationTimeout > 0 {
		waited, err := m.svc.ExpireAwaitingInstallation(ctx, m.installationTimeout)
		if err != nil {
			slog.ErrorContext(ctx, "installation timeout tick failed", "error", err)
		}
		if waited > 0 {
			slog.InfoContext(ctx, "service orders timed out waiting for their installation", "count", waited)
		}
	}
	retried, abandoned, err := m.svc.RetryCompensations(ctx, m.timeout)
	if err != nil {
		slog.ErrorContext(ctx, "compensating deactivation retry tick failed", "error", err)
	}
	if retried > 0 || abandoned > 0 {
		slog.InfoContext(ctx, "compensating deactivations retried", "resent", retried, "abandoned", abandoned)
	}
}

// Run ticks every interval until ctx ends.
func (m *FulfilmentMonitor) Run(ctx context.Context) {
	ticker := time.NewTicker(m.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.Tick(ctx)
		}
	}
}
