package repository

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/rating/internal/core/ports"
)

// ServiceName is the name this service confirms an erase under (evt.privacy.customer.erased).
const ServiceName = "rating"

// The tables the confirmation counts.
const (
	countCharges = "charges"
	countAudit   = "audit.logged_actions"
	countOutbox  = "outbox_events"
)

// chargeEventCustomer is where the payload of evt.billing.charge.created names the customer (the
// billing account is the customer id).
const chargeEventCustomer = "payload->'appliedCustomerBillingRate'->'billingAccount'->>'id'"

// lockCustomer serialises the erase of a customer with the writes that check the ledger for it: a
// charge that read the ledger before the erase committed cannot commit after the erase looked for
// the customer's charges.
func lockCustomer(tx *gorm.DB, ref string) error {
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", ref).Error
}

// erasedLocked reports whether the customer was erased (the tombstone ledger), holding the
// customer's lock until the end of the transaction. A repository without keys, or a write without a
// customer, has nothing to check.
func (r *Repo) erasedLocked(tx *gorm.DB, customerID string) (bool, error) {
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

// CustomerErased reports whether the customer was erased, without taking the customer's lock: it
// lets a caller refuse early, before work that the locked check in the write would discard.
func (r *Repo) CustomerErased(ctx context.Context, customerID string) (bool, error) {
	if r.keys == nil || customerID == "" {
		return false, nil
	}
	var erased bool
	err := GetTx(ctx, r.db).Raw(erasure.LedgerCheckSQL, r.keys.CustomerRef(customerID)).Scan(&erased).Error
	return erased, err
}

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
func NewEraser(db *gorm.DB, keys *erasure.Keys, outboxRetention time.Duration) *Eraser {
	// The configuration is constants that name this service's own columns: the kit refuses only a
	// Match without $1 or an identifier that is not plain, and the tests run the statement.
	scrub, _ := erasure.OutboxScrubStatement(erasure.OutboxScrubConfig{Match: chargeEventCustomer + " = $1"})
	return &Eraser{db: db, keys: keys, retention: erasure.IntervalArg(outboxRetention), scrub: scrub, now: time.Now}
}

// EraseCustomer is the whole erase of one customer in one transaction: it anonymises the customer's
// charges (they stay for the legal period: the customer link is a tombstone id of this run, the
// amounts and the order references stay), redacts the audit copies, scrubs the outbox rows that
// name the customer, writes the tombstone and queues the confirmation. It is idempotent: a second
// run finds nothing, still writes a confirmation (outcome nothing_found).
func (e *Eraser) EraseCustomer(ctx context.Context, customerID string) error {
	ref := e.keys.CustomerRef(customerID)
	tombstone := erasure.NewTombstoneID()
	return e.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// The erase is always a write of the system, whoever is in the context: set before any
		// statement, so the rows the erase writes are never attributed to the customer.
		if err := SetAuditUser(tx, SystemUser); err != nil {
			return err
		}
		if err := lockCustomer(tx, ref); err != nil {
			return err
		}
		charges := tx.Exec("UPDATE charges SET customer_id = ? WHERE customer_id = ?", tombstone, customerID)
		if charges.Error != nil {
			return charges.Error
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
		counts := map[string]int64{countCharges: charges.RowsAffected, countAudit: audit, countOutbox: outbox}
		outcome := erasure.OutcomeNothingFound
		if charges.RowsAffected+audit+outbox > 0 {
			outcome = erasure.OutcomeErased
		}
		return e.confirm(tx, customerID, outcome, counts)
	})
}

// scrubOutbox removes the personal data from the outbox rows that name the customer: the stored
// headers (the acting user) first, then the payload with the kit's statement, which also moves a row
// still waiting to be relayed to DEAD so the relay never publishes the empty body. A row whose
// acting user is the customer loses its headers too, whichever customer its payload names.
func (e *Eraser) scrubOutbox(tx *gorm.DB, customerID string) (int64, error) {
	err := tx.Exec(`UPDATE outbox_events SET headers = NULL WHERE headers IS NOT NULL
		AND (`+chargeEventCustomer+` = ? OR headers->>?::text = ?)`, customerID, rabbitmq.HeaderUserID, customerID).Error
	if err != nil {
		return 0, err
	}
	res := tx.Exec(e.scrub, customerID, e.retention)
	return res.RowsAffected, res.Error
}

// confirm queues evt.privacy.customer.erased (docs/interfaces/customer-erasure.json) in the outbox, in
// the erase transaction, with no headers; the relay publishes it to privacy.events.
func (e *Eraser) confirm(tx *gorm.DB, customerID string, outcome erasure.Outcome, counts map[string]int64) error {
	now := e.now()
	c, err := erasure.NewConfirmation(e.keys, ServiceName, customerID, outcome, now, counts)
	if err != nil {
		return err
	}
	payload, _ := c.Payload() // fails only for what NewConfirmation just validated
	return tx.Create(&OutboxEventModel{
		ID: uuid.NewString(), RoutingKey: erasure.ConfirmationRoutingKey, Payload: json.RawMessage(payload),
		Status: StatusPending, CreatedAt: now.UTC(),
	}).Error
}
