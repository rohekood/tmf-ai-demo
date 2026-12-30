package repository

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"

	"tmf/pkg/erasure"
	"tmf/services/quote/internal/core/domain"
	"tmf/services/quote/internal/core/ports"
)

// ServiceName is the name this service confirms an erase under (evt.privacy.customer.erased).
const ServiceName = "quote"

// The tables the confirmation counts.
const (
	countQuotes = "quotes"
	countCarts  = "priced_carts"
	countAudit  = "audit.logged_actions"
	countOutbox = "outbox_events"
)

// Eraser erases a customer from the service's tables (docs/architecture/PERSONAL_DATA.md s.4.6).
type Eraser struct {
	db        *gorm.DB
	keys      *erasure.Keys
	retention string // the outbox pruner's retention, as an interval
	scrub     string // the outbox scrub statement
	now       func() time.Time
}

var _ ports.CustomerEraser = (*Eraser)(nil)

// NewEraser builds the eraser. outboxRetention is the outbox pruner's retention: PUBLISHED rows
// younger than it are scrubbed, older ones are the pruner's.
//
// The eraser's handle has gorm's logger switched off: gorm logs a failed statement with its
// arguments interpolated, which would put the customer's id into the log of a failed erase
// (docs/architecture/PERSONAL_DATA.md s.4.11: no direct identifiers in logs). The error that is
// returned (and dead-lettered or retried) is the driver's and names no customer either.
func NewEraser(db *gorm.DB, keys *erasure.Keys, outboxRetention time.Duration) *Eraser {
	// The configuration is constants that name this service's own columns: the kit refuses only a
	// Match without $1 or an identifier that is not plain, and the tests run the statement.
	scrub, _ := erasure.OutboxScrubStatement(erasure.OutboxScrubConfig{Match: "payload->>'customerId' = $1"})
	return &Eraser{
		db: db.Session(&gorm.Session{Logger: logger.Discard}), keys: keys,
		retention: erasure.IntervalArg(outboxRetention), scrub: scrub, now: time.Now,
	}
}

// lockCustomer serialises the erase of a customer with the writes that check the ledger for it: a
// priced cart that read the ledger before the erase committed cannot commit after the erase looked
// for the customer's carts.
func lockCustomer(tx *gorm.DB, ref string) error {
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", ref).Error
}

// erased reports whether the customer was erased (the tombstone ledger), holding the customer's lock
// until the end of the transaction. A write without a customer has nothing to check.
func (r *postgresRepo) erased(tx *gorm.DB, customerID string) (bool, error) {
	if r.keys == nil || customerID == "" {
		return false, nil
	}
	ref := r.keys.CustomerRef(customerID)
	if err := lockCustomer(tx, ref); err != nil {
		return false, err
	}
	var erased bool
	if err := tx.Raw(erasure.LedgerCheckSQL, ref).Scan(&erased).Error; err != nil {
		return false, err
	}
	return erased, nil
}

// quiet makes the rest of a transaction a write of the system when the quote it is about to change
// belongs to an erased customer (its customer link is a tombstone id): the acting user there is the
// customer (a self-service call carries the customer's own id) and no later erase delivery would
// redact it, because the audit row names only the tombstone. Only statements run after the call
// are attributed to the system user, so it is called before the first write of the transaction.
func quiet(tx *gorm.DB, customerID string) error {
	if !erasure.IsTombstoneID(customerID) {
		return nil
	}
	return tx.Exec("SELECT set_config('app.current_user', ?, true)", systemUser).Error
}

// EraseCustomer is the whole erase of one customer in one transaction: it deletes the customer's
// quotes that were never accepted and the priced carts, anonymises the accepted quotes (legal
// records, kept for their period: the customer link becomes a tombstone id of this run), redacts the
// audit copies, scrubs the outbox rows that name the customer, writes the tombstone and queues the
// confirmation. It is idempotent: a second run finds nothing, still writes a confirmation (outcome
// nothing_found).
func (e *Eraser) EraseCustomer(ctx context.Context, customerID string) error {
	ref := e.keys.CustomerRef(customerID)
	tombstone := erasure.NewTombstoneID()
	// The erase is always a write of the system, whoever is in the context: a self-service deletion
	// carries the customer's own id, which must not name the rows the erase writes itself, so the identity is set
	// before any statement. The confirmation row carries no user (the outbox has no header column).
	return e.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", systemUser).Error; err != nil {
			return err
		}
		if err := lockCustomer(tx, ref); err != nil {
			return err
		}
		quotes, err := e.eraseQuotes(tx, customerID, tombstone)
		if err != nil {
			return err
		}
		carts := tx.Where("customer_id = ?", customerID).Delete(&PricedCartTable{})
		if carts.Error != nil {
			return carts.Error
		}
		// After the data change: the audit trigger copied the old rows on the update and the delete.
		var audit int64
		if err := tx.Raw(erasure.AuditRedactSQL, customerID, tombstone).Scan(&audit).Error; err != nil {
			return err
		}
		scrubbed := tx.Exec(e.scrub, customerID, e.retention)
		if scrubbed.Error != nil {
			return scrubbed.Error
		}
		if err := tx.Exec(erasure.LedgerInsertSQL, ref).Error; err != nil {
			return err
		}
		counts := map[string]int64{countQuotes: quotes, countCarts: carts.RowsAffected, countAudit: audit, countOutbox: scrubbed.RowsAffected}
		outcome := erasure.OutcomeNothingFound
		if quotes+carts.RowsAffected+audit+scrubbed.RowsAffected > 0 {
			outcome = erasure.OutcomeErased
		}
		return e.confirm(tx, customerID, outcome, counts)
	})
}

// eraseQuotes anonymises the accepted quotes of the customer and deletes the others, and returns how
// many quotes it changed. The rows are locked first: an accept that is committing as the erase runs
// finishes before the erase decides which of the two a quote is, so no quote that became accepted a
// moment ago is deleted and none that is accepted keeps the customer's id.
func (e *Eraser) eraseQuotes(tx *gorm.DB, customerID, tombstone string) (int64, error) {
	var ids []string
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Model(&QuoteTable{}).Where("customer_id = ?", customerID).Pluck("id", &ids).Error; err != nil {
		return 0, err
	}
	kept := tx.Model(&QuoteTable{}).Where("customer_id = ? AND state = ?", customerID, domain.StateAccepted).Update("customer_id", tombstone)
	if kept.Error != nil {
		return 0, kept.Error
	}
	gone := tx.Where("customer_id = ?", customerID).Delete(&QuoteTable{})
	if gone.Error != nil {
		return 0, gone.Error
	}
	return kept.RowsAffected + gone.RowsAffected, nil
}

// confirm queues evt.privacy.customer.erased (docs/interfaces/customer-erasure.json) in the outbox, in
// the erase transaction; the relay publishes it to privacy.events. The row has no user: the outbox
// table has no header column and the relay publishes with its own context.
func (e *Eraser) confirm(tx *gorm.DB, customerID string, outcome erasure.Outcome, counts map[string]int64) error {
	now := e.now()
	c, err := erasure.NewConfirmation(e.keys, ServiceName, customerID, outcome, now, counts)
	if err != nil {
		return err
	}
	payload, _ := c.Payload() // fails only for what NewConfirmation just validated
	return tx.Create(&OutboxTable{
		ID: uuid.NewString(), Topic: erasure.ConfirmationRoutingKey, Payload: json.RawMessage(payload),
		Status: domain.OutboxStatusPending, CreatedAt: now.UTC(),
	}).Error
}
