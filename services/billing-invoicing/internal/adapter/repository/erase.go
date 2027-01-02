package repository

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/google/uuid"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/billing-invoicing/internal/core/ports"
)

// ServiceName is the name this service confirms an erase under (evt.privacy.customer.erased).
const ServiceName = "billing-invoicing"

// The counts the confirmation carries.
const (
	countOutbox  = "outbox_events"
	countHeaders = "outbox_events.headers"
	countLedger  = "ledger_rows_retained"
)

// namesCustomer is true for an outbox row whose payload names the customer: evt.bill.issued
// carries the customer id twice (customerId and billingAccountId, the same value).
const namesCustomer = `payload->>'customerId' = $1 OR payload->>'billingAccountId' = $1`

// actsForCustomer is true for an outbox row written on behalf of the customer: the stored headers
// carry the acting user. The bill run is operator-only, so this is a safety net (PERSONAL_DATA.md 3.9).
var actsForCustomer = fmt.Sprintf(`headers->>'%s' = $1 OR headers->>'%s' = $1`, rabbitmq.HeaderUserID, rabbitmq.HeaderUser)

// ledgerRows counts the rows of the legal ledger keyed by the customer's id ($1): the bills and
// their dependants hold the customer id as billing_account_id (PERSONAL_DATA.md 3.9). They are D3
// records kept for the legal period and not yet anonymised by this release, so an erase that finds
// any confirms "retained", never "erased".
const ledgerRows = `SELECT
    (SELECT count(*) FROM bills WHERE billing_account_id = $1)
  + (SELECT count(*) FROM credit_notes WHERE billing_account_id = $1)
  + (SELECT count(*) FROM order_sagas WHERE billing_account_id = $1)
  + (SELECT count(*) FROM payment_allocations WHERE billing_account_id = $1)
  + (SELECT count(*) FROM terminated_items WHERE billing_account_id = $1)
  + (SELECT count(*) FROM bill_collections WHERE billing_account_id = $1)
  + (SELECT count(*) FROM bill_dunning WHERE billing_account_id = $1)`

// eraseTx is the transaction the erase runs on.
type eraseTx interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	Commit() error
	Rollback() error
}

// Eraser erases a customer from the service's outbox and writes the tombstone
// (docs/architecture/PERSONAL_DATA.md s.4.9).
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

// EraseCustomer scrubs, in one transaction, the outbox rows that name the customer (PENDING, FAILED,
// DEAD and PUBLISHED within the retention), drops the customer as the acting user from the headers,
// writes the tombstone and queues the confirmation. The bills and the rows that hang off them are
// the legal ledger and stay (outcome retained); they are keyed by the customer id until the ledger
// is anonymised. It is idempotent: a second run finds nothing and confirms again.
func (e *Eraser) EraseCustomer(ctx context.Context, customerID string) error {
	customerID = erasure.CanonicalCustomerID(customerID)
	if err := erasure.ValidateCustomerID(customerID); err != nil {
		return err
	}
	ref := e.keys.CustomerRef(customerID)
	tx, err := e.begin(ctx)
	if err != nil {
		return fmt.Errorf("begin erase: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	scrubbed, err := tx.ExecContext(ctx, e.scrub, customerID, e.retention)
	if err != nil {
		return fmt.Errorf("scrub outbox: %w", err)
	}
	cleared, err := tx.ExecContext(ctx, e.headers, customerID)
	if err != nil {
		return fmt.Errorf("clear outbox headers: %w", err)
	}
	var retained int64
	if err := tx.QueryRowContext(ctx, ledgerRows, customerID).Scan(&retained); err != nil {
		return fmt.Errorf("count ledger rows: %w", err)
	}
	if _, err := tx.ExecContext(ctx, erasure.LedgerInsertSQL, ref); err != nil {
		return fmt.Errorf("write tombstone: %w", err)
	}
	scrubbedN, _ := scrubbed.RowsAffected() // cannot fail on the postgres driver
	clearedN, _ := cleared.RowsAffected()
	outcome := erasure.OutcomeNothingFound
	switch {
	case retained > 0:
		outcome = erasure.OutcomeRetained
	case scrubbedN+clearedN > 0:
		outcome = erasure.OutcomeErased
	}
	counts := map[string]int64{countOutbox: scrubbedN, countHeaders: clearedN, countLedger: retained}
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
func (e *Eraser) confirm(ctx context.Context, tx eraseTx, customerID string, outcome erasure.Outcome, counts map[string]int64) error {
	now := e.now()
	// Neither call fails here: the id was validated before the transaction, and the service, the
	// outcome and the time are constants of this package.
	c, _ := erasure.NewConfirmation(e.keys, ServiceName, customerID, outcome, now, counts)
	payload, _ := c.Payload()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO outbox_events (id, routing_key, payload, headers, status, created_at) VALUES ($1, $2, $3, '{}'::jsonb, $4, $5)`,
		uuid.NewString(), erasure.ConfirmationRoutingKey, payload, StatusPending, now.UTC()); err != nil {
		return fmt.Errorf("queue confirmation: %w", err)
	}
	return nil
}
