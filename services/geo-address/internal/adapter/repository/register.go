package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tmf/pkg/audituser"
	"tmf/pkg/erasure"
	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/core/ports"
)

// systemUser is the audit identity of a write that carries no user.
var systemUser = audituser.SystemUser("geo-address")

// defaultPruneBatch is how many expired addresses one pruning transaction deletes.
const defaultPruneBatch = 200

// auditRedactBatchSQL redacts the audit copies of many subjects in one pass (migration 000009);
// $1 and $2 are comma-separated lists of the subject ids and of their tombstone ids.
const auditRedactBatchSQL = `SELECT audit.redact_subjects(string_to_array(?, ','), string_to_array(?, ','))`

// Register is the PostgreSQL address register. An address not validated or read for the retention
// period is expired: Find does not return it and Prune deletes it (docs/ARCHITECTURE.md,
// "Retention of the register").
type Register struct {
	db        *gorm.DB
	retention time.Duration
	batch     int
}

var (
	_ ports.Register = (*Register)(nil)
	_ ports.Pruner   = (*Register)(nil)
)

// RegisterOption configures a Register.
type RegisterOption func(*Register)

// WithRetention sets the period an address is kept after it was last seen (default
// domain.RetentionDefault).
func WithRetention(d time.Duration) RegisterOption { return func(r *Register) { r.retention = d } }

// WithPruneBatch sets how many addresses one pruning transaction deletes (default 200).
func WithPruneBatch(n int) RegisterOption { return func(r *Register) { r.batch = n } }

// NewRegister returns the register over db.
func NewRegister(db *gorm.DB, opts ...RegisterOption) *Register {
	r := &Register{db: db, retention: domain.RetentionDefault, batch: defaultPruneBatch}
	for _, o := range opts {
		o(r)
	}
	return r
}

// Register stores the address unless its fingerprint is already there and returns its id.
//
// Concurrency: the insert is INSERT ... ON CONFLICT (fingerprint) DO NOTHING. A concurrent insert
// of the same address waits on the unique index until the first one commits or rolls back, then
// either inserts (the first one rolled back) or does nothing (it committed); in the second case
// the id is read back, which under READ COMMITTED sees the committed row. No lock is taken
// beforehand and nothing is read before the insert, so there is no check-then-act window. A
// conflict only moves last_seen_at, and only when it is older than domain.TouchAfter (the day
// bucket), so a repeated validation writes a row at most once a day and adds no audit row (the
// audit trigger ignores a change of last_seen_at alone). The touch is part of the insert
// statement, so an address the pruner is about to expire is either revived by it or deleted first
// (the pruner skips a locked row) and then inserted again: a fresh row is never pruned, so
// reading the id back after a conflict that touched nothing cannot find the row gone.
func (r *Register) Register(ctx context.Context, a domain.Address) (string, error) {
	row := AddressTable{
		ID: domain.NewAddressID(), Fingerprint: a.Key(),
		Street: a.Street, Number: a.Number, City: a.City, Zip: a.Zip, Country: a.Country,
	}
	err := withAuditUser(ctx, r.db, func(tx *gorm.DB) error {
		stale := clause.Where{Exprs: []clause.Expression{
			clause.Expr{SQL: "addresses.last_seen_at < now() - make_interval(secs => ?)", Vars: []any{domain.TouchAfter.Seconds()}},
		}}
		res := tx.Clauses(
			clause.OnConflict{
				Columns:   []clause.Column{{Name: "fingerprint"}},
				DoUpdates: clause.Assignments(map[string]any{"last_seen_at": gorm.Expr("now()")}),
				Where:     stale,
			},
			clause.Returning{Columns: []clause.Column{{Name: "id"}}},
		).Create(&row)
		if res.Error != nil || res.RowsAffected == 1 {
			return res.Error
		}
		var existing AddressTable
		if err := tx.First(&existing, "fingerprint = ?", row.Fingerprint).Error; err != nil {
			return err
		}
		row.ID = existing.ID
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("db register address failed: %w", err)
	}
	return row.ID, nil
}

// Find returns the address with the id; an id that is not a canonical UUID is unknown without
// asking the database, and so is an expired one, whether or not the pruner has deleted it yet. A
// read counts as seeing the address (it moves last_seen_at when that is older than
// domain.TouchAfter).
func (r *Register) Find(ctx context.Context, id string) (domain.Address, error) {
	if !domain.IsAddressID(id) {
		return domain.Address{}, domain.ErrUnknownAddress
	}
	var row AddressTable
	err := r.db.WithContext(ctx).First(&row, "id = ? AND last_seen_at >= now() - make_interval(secs => ?)", id, r.retention.Seconds()).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.Address{}, domain.ErrUnknownAddress
	}
	if err != nil {
		return domain.Address{}, fmt.Errorf("db find address failed: %w", err)
	}
	if time.Since(row.LastSeenAt) >= domain.TouchAfter {
		if err := r.touch(ctx, id); err != nil {
			return domain.Address{}, fmt.Errorf("db touch address failed: %w", err)
		}
	}
	return domain.Address{Street: row.Street, Number: row.Number, City: row.City, Zip: row.Zip, Country: row.Country}, nil
}

// touch moves last_seen_at of the address to now. It is not audited (see migration 000007).
func (r *Register) touch(ctx context.Context, id string) error {
	return withAuditUser(ctx, r.db, func(tx *gorm.DB) error {
		return tx.Exec("UPDATE addresses SET last_seen_at = now() WHERE id = ? AND last_seen_at < now() - make_interval(secs => ?)",
			id, domain.TouchAfter.Seconds()).Error
	})
}

// Prune deletes the addresses not seen for the retention period, batch by batch, and returns how
// many it deleted. Each batch is one transaction that also redacts the audit copies of the rows it
// deleted (audit.redact_subject, migration 000008), so a deleted address leaves no street or
// number behind. Several replicas may prune at once: a batch skips the rows another one has
// locked, so each address is deleted, and its audit copies redacted, by exactly one of them.
func (r *Register) Prune(ctx context.Context) (int64, error) {
	var total int64
	for {
		n, err := r.pruneBatch(ctx)
		total += n
		if err != nil {
			return total, fmt.Errorf("db prune addresses failed: %w", err)
		}
		if n < int64(r.batch) {
			return total, nil
		}
	}
}

// pruneBatch deletes and redacts one batch.
func (r *Register) pruneBatch(ctx context.Context) (int64, error) {
	var ids []string
	err := withAuditUser(ctx, r.db, func(tx *gorm.DB) error {
		if err := tx.Raw(`DELETE FROM addresses WHERE id IN (
				SELECT id FROM addresses WHERE last_seen_at < now() - make_interval(secs => ?)
				ORDER BY last_seen_at LIMIT ? FOR UPDATE SKIP LOCKED) RETURNING id`,
			r.retention.Seconds(), r.batch).Scan(&ids).Error; err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		// After the data change: the audit trigger has copied the deleted rows by now. One call
		// for the batch, so the audit table is scanned once, not once per deleted address
		// (migration 000009). The ids are UUIDs and tombstones are erased-<uuid>: neither can hold
		// the comma the lists are split on.
		tombstones := make([]string, len(ids))
		for i := range ids {
			tombstones[i] = erasure.NewTombstoneID()
		}
		return tx.Raw(auditRedactBatchSQL, strings.Join(ids, ","), strings.Join(tombstones, ",")).Scan(new(int64)).Error
	})
	if err != nil {
		return 0, err // the transaction rolled back: nothing was deleted
	}
	return int64(len(ids)), nil
}

// withAuditUser runs fn in a transaction whose first statement sets app.current_user, so the
// audit trigger attributes the writes (docs/architecture/POSTGRES_STANDARDS.md s.5).
func withAuditUser(ctx context.Context, db *gorm.DB, fn func(tx *gorm.DB) error) error {
	user := audituser.FromContext(ctx, systemUser)
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", user).Error; err != nil {
			return err
		}
		return fn(tx)
	})
}
