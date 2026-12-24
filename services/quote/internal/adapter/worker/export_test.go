package worker

import "context"

// ProcessEvents runs one outbox polling pass (test-only export).
func (w *OutboxWorker) ProcessEvents(ctx context.Context) { w.processEvents(ctx) }

// Prune runs one pruning pass (test-only export).
func (p *CartReplicaPruner) Prune(ctx context.Context) { p.prune(ctx) }

// Prune runs one pruning pass (test-only export).
func (p *OutboxPruner) Prune(ctx context.Context) { p.prune(ctx) }
