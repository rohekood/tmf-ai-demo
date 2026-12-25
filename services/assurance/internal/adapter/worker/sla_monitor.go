package worker

import (
	"context"
	"log/slog"
	"time"

	"tmf/services/assurance/internal/core/ports"
)

// SLAMonitor marks the tickets whose SLA due date passed as breached and so publishes
// evt.troubleticket.sla.breached (services/assurance/docs/ARCHITECTURE.md s.8). Any number of
// replicas may run it: the use case locks each ticket with SKIP LOCKED and re-checks it.
type SLAMonitor struct {
	svc      ports.SLAMonitor
	interval time.Duration
}

// NewSLAMonitor returns a monitor that looks every interval.
func NewSLAMonitor(svc ports.SLAMonitor, interval time.Duration) *SLAMonitor {
	return &SLAMonitor{svc: svc, interval: interval}
}

// Tick looks once and logs what it did.
func (m *SLAMonitor) Tick(ctx context.Context) {
	n, err := m.svc.BreachOverdue(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "SLA monitor tick failed", "error", err)
	}
	if n > 0 {
		slog.InfoContext(ctx, "tickets breached their SLA", "count", n)
	}
}

// Run ticks every interval until ctx ends.
func (m *SLAMonitor) Run(ctx context.Context) {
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
