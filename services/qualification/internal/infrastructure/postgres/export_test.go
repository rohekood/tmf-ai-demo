package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"
	"tmf/pkg/erasure"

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

// failingTx turns the statements that contain needle into a failure (a division by zero from the
// database itself) and, when commitErr is set, makes Commit fail: the erase's rollback paths.
type failingTx struct {
	eraseTx
	needle    string
	commitErr error
}

const failingSQL = `SELECT 1/0`

func (f failingTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if f.needle != "" && strings.Contains(query, f.needle) {
		query, args = failingSQL, nil
	}
	return f.eraseTx.ExecContext(ctx, query, args...)
}

func (f failingTx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if f.needle != "" && strings.Contains(query, f.needle) {
		query, args = failingSQL, nil
	}
	return f.eraseTx.QueryRowContext(ctx, query, args...)
}

func (f failingTx) Commit() error {
	if f.commitErr != nil {
		_ = f.Rollback()
		return f.commitErr
	}
	return f.eraseTx.Commit()
}

// FailOn makes the eraser's statements that contain needle fail.
func (e *Eraser) FailOn(db *sql.DB, needle string) {
	e.begin = func(ctx context.Context) (eraseTx, error) {
		tx, err := db.BeginTx(ctx, nil)
		return failingTx{eraseTx: tx, needle: needle}, err
	}
}

// FailCommit makes the eraser's commit fail with err.
func (e *Eraser) FailCommit(db *sql.DB, err error) {
	e.begin = func(ctx context.Context) (eraseTx, error) {
		tx, berr := db.BeginTx(ctx, nil)
		return failingTx{eraseTx: tx, commitErr: err}, berr
	}
}

// FailBegin makes the eraser unable to open its transaction.
func (e *Eraser) FailBegin(err error) {
	e.begin = func(context.Context) (eraseTx, error) { return nil, err }
}

// SetNow fixes the eraser's clock.
func (e *Eraser) SetNow(now func() time.Time) { e.now = now }

// Storable exposes storable.
func Storable(id string) bool { return storable(id) }

// WithoutUser exposes withoutUser.
func WithoutUser(h json.RawMessage) json.RawMessage { return withoutUser(h) }

// Erased exposes erased.
func Erased(ctx context.Context, keys *erasure.Keys, tx DBTX, id string) (bool, error) {
	return erased(ctx, keys, tx, id)
}

// PruneOn runs one pruning batch on ctx as it is, to show it refuses a context without a
// transaction (production always reaches it through RunAs).
func (p *SessionPruner) PruneOn(ctx context.Context) ([]string, error) { return p.pruneOn(ctx) }
