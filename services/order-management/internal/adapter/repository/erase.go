package repository

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tmf/pkg/erasure"
	"tmf/services/order-management/internal/core/domain"
	"tmf/services/order-management/internal/core/ports"
)

// ServiceName is the name this service confirms an erase under (evt.privacy.customer.erased).
const ServiceName = "order-management"

// The tables the confirmation counts.
const (
	countOrders = "product_orders"
	countAudit  = "audit.logged_actions"
	countOutbox = "outbox_events"
)

// Eraser erases a customer from the service's tables (docs/architecture/PERSONAL_DATA.md s.4.6).
type Eraser struct {
	repo      *postgresRepo
	keys      *erasure.Keys
	retention string // the outbox pruner's retention, as an interval
	scrub     string // the outbox scrub statement
	now       func() time.Time
}

var _ ports.CustomerEraser = (*Eraser)(nil)

// NewEraser builds the eraser. outboxRetention is the outbox pruner's retention: PUBLISHED rows
// younger than it are scrubbed, older ones are the pruner's.
func NewEraser(db *gorm.DB, keys *erasure.Keys, outboxRetention time.Duration) *Eraser {
	// The configuration is constants that name this service's own columns: the kit refuses only a
	// Match without $1 or an identifier that is not plain, and the tests run the statement.
	scrub, _ := erasure.OutboxScrubStatement(erasure.OutboxScrubConfig{Match: "payload->>'customerId' = $1"})
	return &Eraser{
		repo: &postgresRepo{db: db}, keys: keys, retention: erasure.IntervalArg(outboxRetention),
		scrub: scrub, now: time.Now,
	}
}

// lockCustomer serialises the erase of a customer with the writes that check the ledger for it: a
// create that read the ledger before the erase committed cannot commit its order after the erase
// looked for the customer's orders.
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

// EraseCustomer is the whole erase of one customer in one transaction: it anonymises the customer's
// product orders (they stay for the legal period: the customer link is a tombstone id of this run, the
// cart keeps items and totals, the fulfilment reason is cleared), redacts the audit copies, scrubs the
// outbox rows that name the customer, writes the tombstone and queues the confirmation. It is
// idempotent: a second run finds nothing, still writes a confirmation (outcome nothing_found).
func (e *Eraser) EraseCustomer(ctx context.Context, customerID string) error {
	ref := e.keys.CustomerRef(customerID)
	tombstone := erasure.NewTombstoneID()
	// The erase is always a write of the system, whoever is in the context: a self-service deletion
	// carries the customer's own id, which must not name the rows the erase writes itself, so the identity is set
	// before any statement. The confirmation row carries the correlation id and no user.
	return e.repo.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", systemUser).Error; err != nil {
			return err
		}
		if err := lockCustomer(tx, ref); err != nil {
			return err
		}
		orders, err := e.anonymiseOrders(tx, customerID, tombstone)
		if err != nil {
			return err
		}
		// After the data change: the audit trigger copied the old rows on the update.
		var audit int64
		if err := tx.Raw(erasure.AuditRedactSQL, customerID, tombstone).Scan(&audit).Error; err != nil {
			return err
		}
		outbox, err := e.scrubOutbox(tx, customerID)
		if err != nil {
			return err
		}
		if err := tx.Exec(erasure.LedgerInsertSQL, ref).Error; err != nil {
			return err
		}
		counts := map[string]int64{countOrders: orders, countAudit: audit, countOutbox: outbox}
		outcome := erasure.OutcomeNothingFound
		if orders+audit+outbox > 0 {
			outcome = erasure.OutcomeErased
		}
		return e.confirm(tx, anonymousCtx(ctx), customerID, outcome, counts)
	})
}

// anonymiseOrders replaces the customer link of every order of the customer and strips the personal
// part of its cart and its fulfilment reason. It returns how many orders it changed.
func (e *Eraser) anonymiseOrders(tx *gorm.DB, customerID, tombstone string) (int64, error) {
	var rows []OrderTable
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id", "cart").
		Where("customer_id = ?", customerID).Find(&rows).Error; err != nil {
		return 0, err
	}
	for _, row := range rows {
		err := tx.Model(&OrderTable{}).Where("id = ?", row.ID).Updates(map[string]any{
			"customer_id":       tombstone,
			"cart":              gorm.Expr("?::jsonb", string(domain.AnonymiseCart(row.Cart, tombstone))),
			"fulfilment_reason": nil,
		}).Error
		if err != nil {
			return 0, err
		}
	}
	return int64(len(rows)), nil
}

// scrubOutbox removes the personal data from the outbox rows that name the customer: the stored
// headers (the acting user) first, then the payload with the kit's statement, which also moves a row
// still waiting to be relayed to DEAD so the relay never publishes the empty body.
func (e *Eraser) scrubOutbox(tx *gorm.DB, customerID string) (int64, error) {
	if err := tx.Exec("UPDATE outbox_events SET headers = NULL WHERE payload->>'customerId' = ? AND headers IS NOT NULL", customerID).Error; err != nil {
		return 0, err
	}
	res := tx.Exec(e.scrub, customerID, e.retention)
	return res.RowsAffected, res.Error
}

// confirm queues evt.privacy.customer.erased (docs/interfaces/customer-erasure.json) in the outbox, in
// the erase transaction; the relay publishes it to privacy.events.
func (e *Eraser) confirm(tx *gorm.DB, ctx context.Context, customerID string, outcome erasure.Outcome, counts map[string]int64) error {
	now := e.now()
	c, err := erasure.NewConfirmation(e.keys, ServiceName, customerID, outcome, now, counts)
	if err != nil {
		return err
	}
	payload, _ := c.Payload() // fails only for what NewConfirmation just validated
	return tx.Create(&OutboxTable{
		ID: uuid.NewString(), Topic: erasure.ConfirmationRoutingKey, Payload: json.RawMessage(payload),
		Status: domain.OutboxStatusPending, CreatedAt: now.UTC(), Headers: outboxHeaders(ctx),
	}).Error
}
