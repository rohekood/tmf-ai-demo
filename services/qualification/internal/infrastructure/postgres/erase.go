package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/google/uuid"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/qualification/internal/core/domain"
	"tmf/services/qualification/internal/core/ports"
)

// ServiceName is the name this service confirms an erase under (evt.privacy.customer.erased).
const ServiceName = "qualification"

// The tables the confirmation counts.
const (
	countSessions = "qualification_sessions"
	countAudit    = "audit.logged_actions"
	countOutbox   = "outbox_events"
	countHeaders  = "outbox_events.headers"
)

// namesCustomer is true for an outbox row written on behalf of the customer: the stored headers
// carry the acting user, the customer's own id (canonical) when they asked. The payload of
// evt.qual.checked names a session, never a customer.
var namesCustomer = fmt.Sprintf(`headers->>'%s' = $1 OR headers->>'%s' = $1`, rabbitmq.HeaderUserID, rabbitmq.HeaderUser)

// eraseTx is the transaction the erase runs on.
type eraseTx interface {
	DBTX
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
	scrub, _ := erasure.OutboxScrubStatement(erasure.OutboxScrubConfig{
		Match: namesCustomer,
		// The relay also holds rows IN_FLIGHT under a lease: one that is not moved to DEAD would be
		// published again, with the scrubbed payload, when its lease expires.
		Relayable: []string{"PENDING", "FAILED", domain.OutboxStatusInFlight},
	})
	return &Eraser{
		begin: func(ctx context.Context) (eraseTx, error) { return db.BeginTx(ctx, nil) },
		keys:  keys, retention: erasure.IntervalArg(outboxRetention), scrub: scrub, now: time.Now,
		headers: `UPDATE outbox_events SET headers = headers - '` + rabbitmq.HeaderUserID + `' - '` + rabbitmq.HeaderUser +
			`' WHERE ` + namesCustomer,
	}
}

// storable is true for an id that can be in the uuid column of qualification_sessions: comparing
// another id there would fail the statement, and the failure would be retried for ever.
func storable(id string) bool {
	u, err := uuid.Parse(id)
	return err == nil && u.String() == id
}

// EraseCustomer is the whole erase of one customer in one transaction: it deletes the customer's
// qualification sessions (they hold the typed street address: operational data, no legal duty,
// class D2), redacts the audit copies, scrubs the outbox rows written on behalf of the customer,
// writes the tombstone and queues the confirmation. It is idempotent: a second run finds nothing,
// still writes a confirmation (outcome nothing_found).
func (e *Eraser) EraseCustomer(ctx context.Context, customerID string) error {
	// One canonical form of the id for the ledger ref and every statement: the rows and the audit
	// copies hold the id in that form (a uuid column).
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
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.current_user', $1, true)`, SystemUser); err != nil {
		return fmt.Errorf("set audit user: %w", err)
	}
	if err := lockCustomer(ctx, tx, ref); err != nil {
		return err
	}
	var sessions int64
	if storable(customerID) {
		res, err := tx.ExecContext(ctx, `DELETE FROM qualification_sessions WHERE customer_id = $1`, customerID)
		if err != nil {
			return fmt.Errorf("delete sessions: %w", err)
		}
		sessions, _ = res.RowsAffected() // cannot fail on the postgres driver
	}
	// After the data change: the audit trigger copied the old rows on the delete.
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
	counts := map[string]int64{countSessions: sessions, countAudit: audit, countOutbox: scrubbedN, countHeaders: clearedN}
	outcome := erasure.OutcomeNothingFound
	if sessions+audit+scrubbedN+clearedN > 0 {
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
func (e *Eraser) confirm(ctx context.Context, tx DBTX, customerID string, outcome erasure.Outcome, counts map[string]int64) error {
	now := e.now()
	// Neither call fails here: the id was validated before the transaction, and the service, the
	// outcome and the time are constants of this package.
	c, _ := erasure.NewConfirmation(e.keys, ServiceName, customerID, outcome, now, counts)
	payload, _ := c.Payload()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO outbox_events (id, routing_key, payload, headers, status, created_at) VALUES ($1, $2, $3, '{}'::jsonb, $4, $5)`,
		uuid.NewString(), erasure.ConfirmationRoutingKey, payload, domain.OutboxStatusPending, now.UTC()); err != nil {
		return fmt.Errorf("queue confirmation: %w", err)
	}
	return nil
}
