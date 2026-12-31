package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/pricing/internal/core/domain"
	"tmf/services/pricing/internal/core/ports"
)

// ServiceName is the name this service confirms an erase under (evt.privacy.customer.erased).
const ServiceName = "pricing"

// The tables the confirmation counts.
const (
	countTiers   = "customer_tiers"
	countCarts   = "pending_carts"
	countAudit   = "audit.logged_actions"
	countOutbox  = "outbox_events"
	countHeaders = "outbox_events.headers"
)

// publishedOutboxHorizon is the retention handed to the outbox scrub: PUBLISHED rows younger than
// it lose their payload. Pricing has no outbox pruner (docs/architecture/PERSONAL_DATA.md s.3.11), so
// every published row is still there and a century covers them all.
const publishedOutboxHorizon = 100 * 365 * 24 * time.Hour

// namesCustomer is true for an outbox row written on behalf of the customer: the relay's headers
// carry the acting user (the customer's own id when they changed their cart). The payloads of
// cmd.cart.price.update name a cart, never a customer.
var namesCustomer = fmt.Sprintf("headers->>'%s' = $1 OR headers->>'%s' = $1", rabbitmq.HeaderUserID, rabbitmq.HeaderUser)

// Eraser erases a customer from the service's tables (docs/architecture/PERSONAL_DATA.md s.4.6).
type Eraser struct {
	db      *gorm.DB
	keys    *erasure.Keys
	scrub   string // the outbox scrub statement
	headers string // clears the user from the headers of the customer's outbox rows
	now     func() time.Time
}

var _ ports.CustomerEraser = (*Eraser)(nil)

// NewEraser builds the eraser.
//
// The eraser's handle has gorm's logger switched off: gorm logs a failed statement with its
// arguments interpolated, which would put the customer's id into the log of a failed erase
// (docs/architecture/PERSONAL_DATA.md s.4.11: no direct identifiers in logs). The error that is
// returned (and dead-lettered or retried) is the driver's and names no customer either.
func NewEraser(db *gorm.DB, keys *erasure.Keys) *Eraser {
	// The configuration is constants that name this service's own columns: the kit refuses only a
	// Match without $1 or an identifier that is not plain, and the tests run the statement.
	scrub, _ := erasure.OutboxScrubStatement(erasure.OutboxScrubConfig{Match: namesCustomer})
	return &Eraser{
		db: db.Session(&gorm.Session{Logger: logger.Discard}), keys: keys, scrub: scrub, now: time.Now,
		headers: "UPDATE outbox_events SET headers = NULL WHERE headers IS NOT NULL AND (" + namesCustomer + ")",
	}
}

// EraseCustomer is the whole erase of one customer in one transaction: it deletes the customer's tier
// and pending carts (operational data, no legal duty: class D2), redacts the audit copies, scrubs the
// outbox rows written on behalf of the customer, writes the tombstone and queues the confirmation. It
// is idempotent: a second run finds nothing, still writes a confirmation (outcome nothing_found).
func (e *Eraser) EraseCustomer(ctx context.Context, customerID string) error {
	// One canonical form of the id for the ledger ref and every statement: the rows and the audit
	// copies hold the id in that form (a uuid column), so an id in another form matches neither.
	customerID = erasure.CanonicalCustomerID(customerID)
	if err := erasure.ValidateCustomerID(customerID); err != nil {
		return err
	}
	ref := e.keys.CustomerRef(customerID)
	tombstone := erasure.NewTombstoneID()
	// The tier and cart columns are uuids: an id that is not one cannot be stored there, and
	// comparing it would fail the statement (and be retried for ever).
	storable := domain.ValidateID("customer", customerID) == nil
	// The erase is always a write of the system, whoever is in the context: a self-service deletion
	// carries the customer's own id, which must not name the rows the erase writes itself, so the
	// identity is set before any statement. The confirmation row carries no user.
	return e.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", systemUser).Error; err != nil {
			return err
		}
		if err := lockCustomer(tx, ref); err != nil {
			return err
		}
		var tiers, carts int64
		if storable {
			t := tx.Where("id = ?", customerID).Delete(&CustomerTierTable{})
			if t.Error != nil {
				return t.Error
			}
			c := tx.Where("customer_id = ?", customerID).Delete(&PendingCartTable{})
			if c.Error != nil {
				return c.Error
			}
			tiers, carts = t.RowsAffected, c.RowsAffected
		}
		// After the data change: the audit trigger copied the old rows on the delete.
		var audit int64
		if err := tx.Raw(erasure.AuditRedactSQL, customerID, tombstone).Scan(&audit).Error; err != nil {
			return err
		}
		scrubbed := tx.Exec(e.scrub, customerID, erasure.IntervalArg(publishedOutboxHorizon))
		if scrubbed.Error != nil {
			return scrubbed.Error
		}
		cleared := tx.Exec(e.headers, customerID)
		if cleared.Error != nil {
			return cleared.Error
		}
		if err := tx.Exec(erasure.LedgerInsertSQL, ref).Error; err != nil {
			return err
		}
		counts := map[string]int64{
			countTiers: tiers, countCarts: carts, countAudit: audit,
			countOutbox: scrubbed.RowsAffected, countHeaders: cleared.RowsAffected,
		}
		outcome := erasure.OutcomeNothingFound
		if tiers+carts+audit+scrubbed.RowsAffected+cleared.RowsAffected > 0 {
			outcome = erasure.OutcomeErased
		}
		return e.confirm(tx, customerID, outcome, counts)
	})
}

// confirm queues evt.privacy.customer.erased (docs/interfaces/customer-erasure.json) in the outbox, in
// the erase transaction; the relay publishes it to privacy.events. The row has no user headers: the
// relay publishes the confirmation with a context that holds no values.
func (e *Eraser) confirm(tx *gorm.DB, customerID string, outcome erasure.Outcome, counts map[string]int64) error {
	now := e.now()
	// Neither call fails here: the id was validated before the transaction, and the service, the
	// outcome and the time are constants of this package.
	c, _ := erasure.NewConfirmation(e.keys, ServiceName, customerID, outcome, now, counts)
	payload, _ := c.Payload()
	return tx.Create(&OutboxTable{
		ID: uuid.NewString(), Topic: erasure.ConfirmationRoutingKey, Payload: json.RawMessage(payload),
		Status: domain.OutboxStatusPending, CreatedAt: now.UTC(),
	}).Error
}
