package repository

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/service-ordering/internal/core/domain"
	"tmf/services/service-ordering/internal/core/ports"
)

// outboxMatch is true for the outbox rows that name the customer (PERSONAL_DATA.md 4.9): the
// state-changed event carries the customer id, and every event and command of an order (its state
// change, the resource and activation commands, the jeopardy alert) the id of the order, which is
// how the rows of the customer's orders are found whatever they carry: the activation command holds
// the place id in its characteristics. $1 is the customer id. It reads the orders, so it runs before
// their customer id is replaced.
const outboxMatch = `payload->'serviceOrder'->>'customerId' = $1 OR EXISTS (
	SELECT 1 FROM service_orders o WHERE o.customer_id = $1 AND (
		payload->'serviceOrder'->>'id' = o.id::text
		OR payload->>'serviceOrderId' = o.id::text
		OR payload->'serviceOrderJeopardyAlert'->'serviceOrder'->>'id' = o.id::text
		OR payload->>'externalId' LIKE o.id::text || ':%'
		OR payload->'resourceOrder'->>'externalId' LIKE o.id::text || ':%'))`

// stripPlaceSQL removes the place id characteristics (domain.PlaceCharacteristics, compared in lower
// case) from the items of the customer's orders ($1 is the customer id). The characteristics column
// is the json array of {name, value} the items are stored with.
var stripPlaceSQL = func() string {
	names := make([]string, len(domain.PlaceCharacteristics))
	for i, n := range domain.PlaceCharacteristics {
		names[i] = "'" + strings.ToLower(n) + "'"
	}
	in := "(" + strings.Join(names, ", ") + ")"
	return `UPDATE service_order_items SET characteristics = COALESCE((
		SELECT jsonb_agg(c ORDER BY n) FROM jsonb_array_elements(characteristics) WITH ORDINALITY AS e(c, n)
		WHERE lower(c->>'name') NOT IN ` + in + `), '[]'::jsonb)
	WHERE service_order_id IN (SELECT id FROM service_orders WHERE customer_id = $1)
	  AND EXISTS (SELECT 1 FROM jsonb_array_elements(characteristics) c WHERE lower(c->>'name') IN ` + in + `)`
}()

// storedFormsSQL finds the forms a uuid customer id is stored under in service_orders: upper or
// mixed case, braced, unhyphenated or urn:uuid: (order-management never canonicalised customerId,
// so orders written before the service did hold them). $1 is the canonical id without hyphens. It
// is a scan of service_orders, which an erase, a rare event, can afford; it is run only for a uuid.
const storedFormsSQL = `SELECT DISTINCT customer_id FROM service_orders
	WHERE lower(regexp_replace(btrim(customer_id), '^urn:uuid:|^\{|\}$|-', '', 'gi')) = $1`

// hexUUID is a canonical uuid with its hyphens removed.
var hexUUID = regexp.MustCompile(`^[0-9a-f]{32}$`)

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

func (r *ErasureRepo) lock(tx *gorm.DB, customerID string) error {
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", r.ref(customerID)).Error
}

// IsErased implements ports.ErasureGuard: the lock first, then the ledger.
func (r *ErasureRepo) IsErased(ctx context.Context, customerID string) (bool, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return false, err
	}
	if err := r.lock(tx, customerID); err != nil {
		return false, err
	}
	var erased bool
	if err := tx.Raw(erasure.LedgerCheckSQL, r.ref(customerID)).Scan(&erased).Error; err != nil {
		return false, err
	}
	return erased, nil
}

// ActAsSystem implements ports.ErasureGuard.
func (r *ErasureRepo) ActAsSystem(ctx context.Context) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	return SetAuditUser(tx, SystemUser)
}

// Erase implements ports.ErasureStore (PERSONAL_DATA.md 3.12, 4.6, 4.8, 4.9). The orders stay, as the
// operational record of the network work and for the 7-year period of the product orders behind
// an invoice (4.7), under the tombstone id; the place id characteristics of their items go.
func (r *ErasureRepo) Erase(ctx context.Context, ids []string, tombstone string) (domain.ErasureResult, error) {
	var res domain.ErasureResult
	tx, err := WriteTx(ctx)
	if err != nil {
		return res, err
	}
	if err := r.lock(tx, ids[0]); err != nil {
		return res, err
	}
	ids, err = r.withStoredForms(tx, ids)
	if err != nil {
		return res, err
	}
	var orderIDs []string
	if err := tx.Model(&OrderModel{}).Where("customer_id IN ?", ids).Order("id").Pluck("id", &orderIDs).Error; err != nil {
		return res, err
	}
	for _, id := range ids {
		// Before the data change: the match reads the customer's orders.
		n, err := r.scrubOutbox(tx, id)
		if err != nil {
			return res, err
		}
		res.OutboxRows += n
		items := tx.Exec(stripPlaceSQL, id)
		if items.Error != nil {
			return res, items.Error
		}
		res.Items += items.RowsAffected
	}
	upd := tx.Model(&OrderModel{}).Where("customer_id IN ?", ids).Update("customer_id", tombstone)
	if upd.Error != nil {
		return res, upd.Error
	}
	res.Orders = upd.RowsAffected
	// After the data change: the audit trigger copied the old rows on the updates. An item's audit
	// rows carry the order id, not the customer id, so they are found by the order ids.
	for _, subject := range append(append([]string{}, ids...), orderIDs...) {
		var n int64
		if err := tx.Raw(erasure.AuditRedactSQL, subject, tombstone).Scan(&n).Error; err != nil {
			return res, err
		}
		res.AuditRows += n
	}
	return res, nil
}

// withStoredForms adds to ids the other forms of the customer's uuid that service_orders holds
// (storedFormsSQL), so the erase reaches orders stored before the id was canonicalised whatever
// form the event names the customer by. An id that is not a uuid is matched exactly, as before.
func (r *ErasureRepo) withStoredForms(tx *gorm.DB, ids []string) ([]string, error) {
	hex := strings.ReplaceAll(domain.CanonicalCustomerID(ids[0]), "-", "")
	if !hexUUID.MatchString(hex) {
		return ids, nil
	}
	var stored []string
	if err := tx.Raw(storedFormsSQL, hex).Scan(&stored).Error; err != nil {
		return nil, err
	}
	out := append([]string{}, ids...)
	for _, f := range stored {
		if !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	return out, nil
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
