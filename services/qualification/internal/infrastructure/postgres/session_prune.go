package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/lib/pq"

	"tmf/pkg/erasure"
	"tmf/services/qualification/internal/core/ports"
)

// DefaultPruneBatch is how many sessions one pruning transaction deletes.
const DefaultPruneBatch = 200

// The clock of the session expiry is the database's, for the read filter (Get) and for the
// pruner alike, so a session the RPC refuses as expired is one the pruner will delete once the
// grace period has passed, whatever the clock of a replica says. The columns are TIMESTAMP
// (UTC wall clock, written by the service), hence the conversion of now().
const dbNowUTC = `(now() AT TIME ZONE 'UTC')`

// SessionPruner deletes the qualification sessions that expired longer ago than the grace period.
type SessionPruner struct {
	tm    *TxManager
	grace time.Duration
	batch int
}

var _ ports.SessionPruner = (*SessionPruner)(nil)

// NewSessionPruner builds the pruner: a session is deleted once expires_at is older than grace,
// batch sessions per transaction.
func NewSessionPruner(tm *TxManager, grace time.Duration, batch int) *SessionPruner {
	return &SessionPruner{tm: tm, grace: grace, batch: batch}
}

// Prune deletes the expired sessions, batch by batch, and returns how many it deleted in all. The
// anonymous ones (no customer id) are deleted too: a customer erasure cannot reach them. Each
// batch is one short transaction as the system user that also redacts the audit copies of what it
// deleted (audit.redact_sessions, migration 000011, the whitelist of the erase), so no street or
// number is left behind. Replicas skip the rows another one has locked (FOR UPDATE SKIP LOCKED).
func (p *SessionPruner) Prune(ctx context.Context) (int64, error) {
	var total int64
	for {
		n, err := p.pruneBatch(ctx)
		total += n
		if err != nil {
			return total, fmt.Errorf("db prune sessions failed: %w", err)
		}
		if n < int64(p.batch) {
			return total, nil
		}
	}
}

func (p *SessionPruner) pruneBatch(ctx context.Context) (int64, error) {
	var ids []string
	err := p.tm.RunAs(ctx, SystemUser, func(ctx context.Context) (err error) {
		ids, err = p.pruneOn(ctx)
		return err
	})
	if err != nil {
		return 0, err // the transaction rolled back: nothing was deleted
	}
	return int64(len(ids)), nil
}

// pruneOn deletes and redacts one batch on the transaction in ctx, through WriteTx, and returns
// the ids it deleted.
func (p *SessionPruner) pruneOn(ctx context.Context) ([]string, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return nil, err
	}
	var ids []string
	err = tx.QueryRowContext(ctx, `WITH gone AS (DELETE FROM qualification_sessions WHERE id IN (
			SELECT id FROM qualification_sessions
			WHERE expires_at < `+dbNowUTC+` - make_interval(secs => $1)
			ORDER BY expires_at LIMIT $2 FOR UPDATE SKIP LOCKED) RETURNING id)
		SELECT COALESCE(array_agg(id::text), '{}') FROM gone`,
		p.grace.Seconds(), p.batch).Scan(pq.Array(&ids))
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	// After the data change: the audit trigger has copied the deleted rows by now.
	tombstones := make([]string, len(ids))
	for i := range ids {
		tombstones[i] = erasure.NewTombstoneID()
	}
	var redacted int64
	if err := tx.QueryRowContext(ctx, `SELECT audit.redact_sessions($1, $2)`, pq.Array(ids), pq.Array(tombstones)).Scan(&redacted); err != nil {
		return nil, err
	}
	return ids, nil
}
