package repository

import (
	"context"
	"encoding/json"
	"time"

	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/appointment/internal/core/domain"
	"tmf/services/appointment/internal/core/ports"
)

// outboxMatch is true for the outbox rows that name the customer (PERSONAL_DATA.md 4.9): an
// appointment event carries the customer id, and every appointment and work order event the id of
// the appointment, which is how the events of the customer's visits are found whatever they carry
// ($1 is the customer id). It reads the appointments, so it runs before their links are removed.
// The anonymised cancel events of the visits the erase cancelled (payload.anonymised, ids and state
// only) are not among them: they name nobody and are relayed.
const outboxMatch = `COALESCE(payload->>'anonymised', '') <> 'true' AND (
	payload->'appointment'->>'customerId' = $1
	OR payload->'appointment'->>'id' IN (SELECT id::text FROM appointments WHERE customer_id = $1)
	OR payload->'workOrder'->>'appointmentId' IN (SELECT id::text FROM appointments WHERE customer_id = $1))`

// cancelledByErase counts the visits of the customer (`$1`) that erases cancelled, whichever delivery
// did it: Scheduling.CancelForErasure is the only writer of an anonymised evt.appointment.cancelled,
// one row per cancel, in the cancel's own transaction. It reads the appointments, so it runs before
// their links are removed, and the scrub leaves these rows (outboxMatch).
const cancelledByErase = `SELECT count(*) FROM outbox_events WHERE routing_key = 'evt.appointment.cancelled'
	AND payload->>'anonymised' = 'true'
	AND payload->'appointment'->>'id' IN (SELECT id::text FROM appointments WHERE customer_id = $1)`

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

// LiveAppointmentIDs implements ports.ErasureStore.
func (r *ErasureRepo) LiveAppointmentIDs(ctx context.Context, customerID string) ([]string, error) {
	var ids []string
	err := GetTx(ctx, r.db).Model(&AppointmentModel{}).
		Where("customer_id = ? AND status = ?", customerID, domain.AppointmentConfirmed).
		Order("slot_start, id").Pluck("id", &ids).Error
	return ids, err
}

// Anonymise implements ports.ErasureStore (PERSONAL_DATA.md 3.6 and 4.6): the appointment stays as an
// anonymous booking of the technician's time until the work order's own retention ends, with the
// customer, the order and the place (id, city, postcode) removed, and its work order follows. The
// columns are NOT NULL with ” as "none", which the unique index on the live order (000006) and the
// slot search already read as "no order".
func (r *ErasureRepo) Anonymise(ctx context.Context, customerID, tombstone string) (domain.ErasureResult, error) {
	var res domain.ErasureResult
	tx, err := WriteTx(ctx)
	if err != nil {
		return res, err
	}
	var orders []string
	err = tx.Model(&AppointmentModel{}).Where("customer_id = ? AND order_id <> ''", customerID).
		Distinct().Order("order_id").Pluck("order_id", &orders).Error
	if err != nil {
		return res, err
	}
	// Before the data change: both read the customer's appointments. The cancelled count is read from
	// the database, not from the delivery that commits: earlier deliveries cancelled some.
	if err := tx.Raw(cancelledByErase, customerID).Scan(&res.Cancelled).Error; err != nil {
		return res, err
	}
	res.OutboxRows, err = r.scrubOutbox(tx, customerID)
	if err != nil {
		return res, err
	}
	work := tx.Exec(`UPDATE work_orders SET order_id = '' WHERE order_id <> ''
		AND appointment_id IN (SELECT id FROM appointments WHERE customer_id = ?)`, customerID)
	if work.Error != nil {
		return res, work.Error
	}
	res.WorkOrders = work.RowsAffected
	appts := tx.Exec(`UPDATE appointments SET customer_id = '', order_id = '', place_id = '', place_city = '', place_postcode = ''
		WHERE customer_id = ?`, customerID)
	if appts.Error != nil {
		return res, appts.Error
	}
	res.Appointments = appts.RowsAffected
	// After the data change: the audit trigger copied the old rows on the updates. A work order's
	// audit rows carry the order id, not the customer id, so they are found by the order ids the
	// customer's appointments held.
	for _, subject := range append([]string{customerID}, orders...) {
		var n int64
		if err := tx.Raw(erasure.AuditRedactSQL, subject, tombstone).Scan(&n).Error; err != nil {
			return res, err
		}
		res.AuditRows += n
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
// (the confirmation names a service and a customer_ref, never a person). The relay publishes it to
// privacy.events.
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
