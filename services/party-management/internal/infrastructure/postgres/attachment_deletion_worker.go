package postgres

import (
	"context"
	"log/slog"
	"time"
)

// attachmentSweeper is what the worker runs on each tick: *AttachmentDeleter in production.
type attachmentSweeper interface {
	Process(ctx context.Context, limit int) (deleted, failed int, err error)
}

// AttachmentDeletionWorker polls the queue of external attachment objects of erased persons and
// deletes them through the store port. It is a database poller, not a queue consumer, and it runs by
// default: an erasure deletes the external objects unless the store refuses (see package attachmentstore).
type AttachmentDeletionWorker struct {
	sweeper      attachmentSweeper
	batchSize    int
	pollInterval time.Duration
}

// NewAttachmentDeletionWorker builds the worker: a batch of 20 every 30 seconds (failures wait for
// their own backoff, so a tick that finds nothing due is cheap).
func NewAttachmentDeletionWorker(d *AttachmentDeleter) *AttachmentDeletionWorker {
	return &AttachmentDeletionWorker{sweeper: d, batchSize: 20, pollInterval: 30 * time.Second}
}

// Start runs until ctx ends.
func (w *AttachmentDeletionWorker) Start(ctx context.Context) {
	slog.Info("Starting Attachment Deletion Worker...")
	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			slog.Info("Stopping Attachment Deletion Worker...")
			return
		case <-ticker.C:
			w.processBatch(ctx)
		}
	}
}

func (w *AttachmentDeletionWorker) processBatch(ctx context.Context) {
	deleted, failed, err := w.sweeper.Process(ctx, w.batchSize)
	if err != nil {
		slog.Error("Error processing attachment deletions", "error", err)
		return
	}
	if deleted+failed > 0 {
		slog.Info("external attachment objects processed", "deleted", deleted, "failed", failed)
	}
}
