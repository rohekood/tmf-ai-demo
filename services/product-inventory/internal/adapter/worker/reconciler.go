// Package worker holds the background jobs of Product Inventory.
package worker

import (
	"context"
	"log/slog"
	"time"

	"tmf/services/product-inventory/internal/core/ports"
)

// Reconciler periodically retries the completed orders whose products could not be created when
// their event was handled (an Order Management outage longer than the consumer's retries).
type Reconciler struct {
	uc       ports.ProductUseCase
	interval time.Duration
	batch    int
}

// NewReconciler retries up to batch pending orders every interval.
func NewReconciler(uc ports.ProductUseCase, interval time.Duration, batch int) *Reconciler {
	return &Reconciler{uc: uc, interval: interval, batch: batch}
}

// Start reconciles once, then on every tick, until ctx ends.
func (r *Reconciler) Start(ctx context.Context) {
	r.reconcile(ctx)
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.reconcile(ctx)
		}
	}
}

func (r *Reconciler) reconcile(ctx context.Context) {
	n, err := r.uc.ReconcilePending(ctx, r.batch)
	if err != nil {
		slog.Error("reconciling pending orders failed", "error", err)
		return
	}
	if n > 0 {
		slog.Info("reconciled pending orders", "count", n)
	}
}
