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

// VerifySameRequest runs verifySameRequest in a throwaway transaction.
func VerifySameRequest(ctx context.Context, db *sql.DB, s *domain.QualificationSession) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	return verifySameRequest(ctx, tx, s)
}
