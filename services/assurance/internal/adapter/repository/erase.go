package repository

import (
	"context"
	"encoding/json"
	"time"

	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/assurance/internal/core/domain"
	"tmf/services/assurance/internal/core/ports"
)

// outboxMatch is true for the outbox rows that name the customer (PERSONAL_DATA.md 4.9): a ticket
// event carries the customer id, and every ticket event the id of the ticket, which is how the
// events of the customer's tickets are found whatever they carry (their name, description and
// resolution are free text) ($1 is the customer id). It reads the tickets, so it runs before their
// links are removed.
const outboxMatch = `payload->'troubleTicket'->>'customerId' = $1
	OR payload->'troubleTicket'->>'id' IN (SELECT id::text FROM trouble_tickets WHERE customer_id = $1)`

// ErasureRepo is the PostgreSQL side of the erase of a customer's data and of the late-write guard.
type ErasureRepo struct {
	db        *gorm.DB
	keys      *erasure.Keys
	retention string // the outbox pruner's retention, as an interval
	scrub     string // the outbox scrub statement
}

var _ ports.ErasureStore = (*ErasureRepo)(nil)

// NewErasureRepo builds the store. keys turn a customer id into the customer_ref of the tombstone
// ledger (4.5); outboxRetention is the outbox pruner's: PUBLISHED rows younger than it are scrubbed,
// older ones are the pruner's.
func NewErasureRepo(db *gorm.DB, keys *erasure.Keys, outboxRetention time.Duration) *ErasureRepo {
	// The configuration is a constant that names this service's own columns: the kit refuses only a
	// Match without $1, and the tests run the statement.
	scrub, _ := erasure.OutboxScrubStatement(erasure.OutboxScrubConfig{Match: outboxMatch})
	return &ErasureRepo{db: db, keys: keys, retention: erasure.IntervalArg(outboxRetention), scrub: scrub}
}

func (r *ErasureRepo) ref(customerID string) string {
	return r.keys.CustomerRef(domain.CanonicalCustomerID(customerID))
}

// LockCustomer serialises, for the transaction, everything that writes the data of one customer
// against that customer's erase: the erase takes the same lock before it writes the ledger, so a
// write either commits first (and the erase removes it) or sees the ledger and writes nothing.
func (r *ErasureRepo) LockCustomer(ctx context.Context, customerID string) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", r.ref(customerID)).Error
}

// IsErased implements ports.ErasureGuard: the lock first, then the ledger.
func (r *ErasureRepo) IsErased(ctx context.Context, customerID string) (bool, error) {
	if err := r.LockCustomer(ctx, customerID); err != nil {
		return false, err
	}
	var erased bool
	if err := GetTx(ctx, r.db).Raw(erasure.LedgerCheckSQL, r.ref(customerID)).Scan(&erased).Error; err != nil {
		return false, err
	}
	return erased, nil
}

// Anonymise implements ports.ErasureStore (PERSONAL_DATA.md 3.12 and 4.6): the ticket stays as an
// operational record, with the free text an operator typed (name, description, resolution, status
// change reason) cleared and the customer link replaced by the tombstone id.
func (r *ErasureRepo) Anonymise(ctx context.Context, customerID, tombstone string) (domain.ErasureResult, error) {
	var res domain.ErasureResult
	tx, err := WriteTx(ctx)
	if err != nil {
		return res, err
	}
	// Row locks first: a status change or an SLA breach of one of the customer's tickets that is
	// running holds its ticket's row and writes its outbox row before it commits. Waiting for it
	// here means the scrub below sees that row, and one that starts later waits for this erase (the
	// breach monitor skips the locked row).
	if err := tx.Exec("SELECT 1 FROM trouble_tickets WHERE customer_id = ? FOR UPDATE", customerID).Error; err != nil {
		return res, err
	}
	res.OutboxRows, err = r.scrubOutbox(tx, customerID)
	if err != nil {
		return res, err
	}
	tickets := tx.Exec(`UPDATE trouble_tickets SET name = '', description = '', resolution = '', status_change_reason = '', customer_id = ?
		WHERE customer_id = ?`, tombstone, customerID)
	if tickets.Error != nil {
		return res, tickets.Error
	}
	res.Tickets = tickets.RowsAffected
	// After the data change: the audit trigger copied the old rows on the update.
	if err := tx.Raw(erasure.AuditRedactSQL, customerID, tombstone).Scan(&res.AuditRows).Error; err != nil {
		return res, err
	}
	return res, nil
}

// scrubOutbox removes the personal data from the outbox rows that name the customer: the stored
// headers (the acting user) first, then the payload with the kit's statement, which also moves a
// row still waiting to be relayed to DEAD so the relay never publishes the empty body.
func (r *ErasureRepo) scrubOutbox(tx *gorm.DB, customerID string) (int64, error) {
	if err := tx.Exec("UPDATE outbox_events SET headers = NULL WHERE headers IS NOT NULL AND ("+outboxMatch+")", customerID).Error; err != nil {
		return 0, err
	}
	res := tx.Exec(r.scrub, customerID, r.retention)
	return res.RowsAffected, res.Error
}

// RecordErased implements ports.ErasureStore.
func (r *ErasureRepo) RecordErased(ctx context.Context, customerID string) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	return tx.Exec(erasure.LedgerInsertSQL, r.ref(customerID)).Error
}

// QueueConfirmation implements ports.ErasureStore: the row carries the correlation id and no user
// (the confirmation names a service and a customer_ref, never a person). The relay publishes it
// to privacy.events.
func (r *ErasureRepo) QueueConfirmation(ctx context.Context, c erasure.Confirmation) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	payload, err := c.Payload()
	if err != nil {
		return err
	}
	headers := map[string]string{}
	if id, ok := ctx.Value(rabbitmq.ContextKeyCorrelationID).(string); ok && id != "" {
		headers[rabbitmq.HeaderCorrelationID] = id
	}
	stored, _ := json.Marshal(headers) // a map of strings
	return tx.Create(&OutboxEventModel{
		RoutingKey: erasure.ConfirmationRoutingKey, Payload: payload, Headers: stored, Status: StatusPending,
	}).Error
}
