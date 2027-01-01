package repository

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/google/uuid"

	"tmf/pkg/audituser"
	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/order-decomposition/internal/core/domain"
	"tmf/services/order-decomposition/internal/core/ports"
)

// ServiceName is the name this service confirms an erase under (evt.privacy.customer.erased).
const ServiceName = "order-decomposition"

// The tables the confirmation counts.
const (
	countDecompositions = "decompositions"
	countAudit          = "audit.logged_actions"
	countOutbox         = "outbox_events"
	countHeaders        = "outbox_events.headers"
)

// namesCustomer is true for an outbox row whose payload names the customer: cmd.service.order.create
// carries the service order (customerId, and the place id as a characteristic), and the
// nothing-to-fulfil state change carries it under serviceOrder.
const namesCustomer = `payload->>'customerId' = $1 OR payload->'serviceOrder'->>'customerId' = $1`

// actsForCustomer is true for an outbox row written on behalf of the customer: the stored headers
// carry the acting user, the customer's own id (canonical) when they asked.
var actsForCustomer = fmt.Sprintf(`headers->>'%s' = $1 OR headers->>'%s' = $1`, rabbitmq.HeaderUserID, rabbitmq.HeaderUser)

// anonymiseDecompositions is the D3 action of PERSONAL_DATA.md s.4.6 for the legal record of an
// order: $1 is the customer id, $2 the tombstone id. The customer link is replaced in the column and
// in the service order, and the SiteID characteristic (the place id) is removed from every item;
// the rest of the record (order, saga, items, states) stays. A service order whose items are not an
// array is left as it is.
const anonymiseDecompositions = `UPDATE decompositions SET
    customer_id = $2::text,
    updated_at = CURRENT_TIMESTAMP,
    service_order = jsonb_set(
        CASE WHEN jsonb_typeof(service_order -> 'serviceOrderItem') = 'array' THEN
            jsonb_set(service_order, '{serviceOrderItem}', (
                SELECT COALESCE(jsonb_agg(
                    CASE WHEN jsonb_typeof(t.item #> '{service,serviceCharacteristic}') = 'array' THEN
                        jsonb_set(t.item, '{service,serviceCharacteristic}', COALESCE((
                            SELECT jsonb_agg(c.ch)
                            FROM jsonb_array_elements(t.item #> '{service,serviceCharacteristic}') AS c(ch)
                            WHERE c.ch ->> 'name' IS DISTINCT FROM '` + domain.SiteIDCharacteristic + `'), '[]'::jsonb))
                    ELSE t.item END
                    ORDER BY t.ord), '[]'::jsonb)
                FROM jsonb_array_elements(service_order -> 'serviceOrderItem') WITH ORDINALITY AS t(item, ord)))
        ELSE service_order END,
        '{customerId}', to_jsonb($2::text))
WHERE customer_id = $1`

// eraseTx is the transaction the erase runs on.
type eraseTx interface {
	dbtx
	Commit() error
	Rollback() error
}

// Eraser erases a customer from the service's tables (docs/architecture/PERSONAL_DATA.md s.4.6).
type Eraser struct {
	begin     func(ctx context.Context) (eraseTx, error)
	keys      *erasure.Keys
	retention string // the outbox pruner's retention, as an interval
	scrub     string // the outbox scrub statement
	headers   string // clears the user from the headers of the customer's outbox rows
	now       func() time.Time
}

var _ ports.CustomerEraser = (*Eraser)(nil)

// NewEraser builds the eraser. outboxRetention is the outbox pruner's retention: PUBLISHED rows
// younger than it are scrubbed, older ones are the pruner's.
func NewEraser(db *sql.DB, keys *erasure.Keys, outboxRetention time.Duration) *Eraser {
	// The configuration is constants that name this service's own columns: the kit refuses only a
	// Match without $1 or an identifier that is not plain, and the tests run the statement.
	scrub, _ := erasure.OutboxScrubStatement(erasure.OutboxScrubConfig{Match: namesCustomer})
	return &Eraser{
		begin: func(ctx context.Context) (eraseTx, error) { return db.BeginTx(ctx, nil) },
		keys:  keys, retention: erasure.IntervalArg(outboxRetention), scrub: scrub, now: time.Now,
		headers: `UPDATE outbox_events SET headers = headers - '` + rabbitmq.HeaderUserID + `' - '` + rabbitmq.HeaderUser +
			`' WHERE ` + actsForCustomer,
	}
}

// EraseCustomer is the whole erase of one customer in one transaction: it anonymises the customer's
// decompositions (legal records behind an invoice: the customer link is replaced by a tombstone id
// and the place id is removed), redacts the audit copies, scrubs the outbox rows written on behalf of
// the customer, writes the tombstone and queues the confirmation. It is idempotent: a second run
// finds nothing, still writes a confirmation (outcome nothing_found).
func (e *Eraser) EraseCustomer(ctx context.Context, customerID string) error {
	// One canonical form of the id for the ledger ref and every statement: the rows and the audit
	// copies hold the id in that form (the use case canonicalises what it stores).
	customerID = erasure.CanonicalCustomerID(customerID)
	if err := erasure.ValidateCustomerID(customerID); err != nil {
		return err
	}
	ref := e.keys.CustomerRef(customerID)
	tombstone := erasure.NewTombstoneID()
	tx, err := e.begin(ctx)
	if err != nil {
		return fmt.Errorf("begin erase: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// The erase is always a write of the system, whoever is in the context: a self-service deletion
	// carries the customer's own id, which must not name the rows the erase writes itself.
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.current_user', $1, true)`, audituser.SystemUser("order-decomposition")); err != nil {
		return fmt.Errorf("set audit user: %w", err)
	}
	if err := lockCustomer(ctx, tx, ref); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, anonymiseDecompositions, customerID, tombstone)
	if err != nil {
		return fmt.Errorf("anonymise decompositions: %w", err)
	}
	decompositions, _ := res.RowsAffected() // cannot fail on the postgres driver
	// After the data change: the audit trigger copied the old rows on the update.
	var audit int64
	if err := tx.QueryRowContext(ctx, erasure.AuditRedactSQL, customerID, tombstone).Scan(&audit); err != nil {
		return fmt.Errorf("redact audit: %w", err)
	}
	scrubbed, err := tx.ExecContext(ctx, e.scrub, customerID, e.retention)
	if err != nil {
		return fmt.Errorf("scrub outbox: %w", err)
	}
	cleared, err := tx.ExecContext(ctx, e.headers, customerID)
	if err != nil {
		return fmt.Errorf("clear outbox headers: %w", err)
	}
	if _, err := tx.ExecContext(ctx, erasure.LedgerInsertSQL, ref); err != nil {
		return fmt.Errorf("write tombstone: %w", err)
	}
	scrubbedN, _ := scrubbed.RowsAffected()
	clearedN, _ := cleared.RowsAffected()
	counts := map[string]int64{countDecompositions: decompositions, countAudit: audit, countOutbox: scrubbedN, countHeaders: clearedN}
	outcome := erasure.OutcomeNothingFound
	if decompositions+audit+scrubbedN+clearedN > 0 {
		outcome = erasure.OutcomeErased
	}
	if err := e.confirm(ctx, tx, customerID, outcome, counts); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit erase: %w", err)
	}
	return nil
}

// confirm queues evt.privacy.customer.erased (docs/interfaces/customer-erasure.json) in the outbox,
// in the erase transaction; the relay publishes it to privacy.events. The row has no user headers.
func (e *Eraser) confirm(ctx context.Context, tx dbtx, customerID string, outcome erasure.Outcome, counts map[string]int64) error {
	now := e.now()
	// Neither call fails here: the id was validated before the transaction, and the service, the
	// outcome and the time are constants of this package.
	c, _ := erasure.NewConfirmation(e.keys, ServiceName, customerID, outcome, now, counts)
	payload, _ := c.Payload()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO outbox_events (id, topic, payload, headers, status, created_at) VALUES ($1, $2, $3, '{}'::jsonb, $4, $5)`,
		uuid.NewString(), erasure.ConfirmationRoutingKey, payload, domain.OutboxStatusPending, now.UTC()); err != nil {
		return fmt.Errorf("queue confirmation: %w", err)
	}
	return nil
}
