package postgres

import (
	"context"
	"database/sql"
	"time"

	"tmf/services/qualification/internal/core/domain"
)

// SetClaimSQL lets tests substitute the claim query to exercise error paths.
func (w *OutboxWorker) SetClaimSQL(q string) { w.claimSQL = q }

// ClaimOutboxSQL exposes the production query so tests can assert on it.
const ClaimOutboxSQL = claimOutboxSQL

// SetLease lets tests shorten the claim lease.
func (w *OutboxWorker) SetLease(d time.Duration) { w.lease = d }

// SetPublishTimeout lets tests shorten the per-publish deadline.
func (w *OutboxWorker) SetPublishTimeout(d time.Duration) { w.publishTimeout = d }

// VerifySameRequest runs verifySameRequest on db.
func VerifySameRequest(ctx context.Context, db *sql.DB, s *domain.QualificationSession) error {
	return verifySameRequest(ctx, db, s)
}

// ClaimOn and ExecOn run the worker's statements on ctx as they are, to show they refuse a
// context without a transaction (production always reaches them through RunAs).
func (w *OutboxWorker) ClaimOn(ctx context.Context) ([]domain.OutboxEvent, error) {
	return w.claimOn(ctx)
}

func (w *OutboxWorker) ExecOn(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return w.execOn(ctx, query, args...)
}
