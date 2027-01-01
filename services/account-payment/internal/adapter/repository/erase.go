package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/account-payment/internal/core/ports"
)

// ServiceName is the name this service confirms an erase under (evt.privacy.customer.erased).
const ServiceName = "account-payment"

// The text an erase leaves in the columns it replaces (PERSONAL_DATA.md 4.6). The payment method of
// a payment is the D4 token: replaced by erasedPaymentMethod, never by a hash.
const (
	erasedAccountName   = "Erased billing account"
	erasedPaymentMethod = "erased"
)

// The tables the confirmation counts.
const (
	countAccounts = "billing_accounts"
	countPayments = "payments"
	countConsents = "recurring_payment_consents"
	countAudit    = "audit.logged_actions"
	countOutbox   = "outbox_events"
)

// outboxMatch is true for the outbox rows that name the customer: the refund notice carries the
// customerId, and the billing account of the customer (which names it just as well) is looked up
// before the erase renames it.
const outboxMatch = `payload->>'customerId' = $1 OR payload->>'billingAccountId' IN (SELECT id::text FROM billing_accounts WHERE customer_id = $1)`

// Eraser erases a customer from the service's tables (docs/architecture/PERSONAL_DATA.md 4.6) and,
// as the retention job's store, deletes what the legal period no longer covers (4.7).
type Eraser struct {
	repo      *postgresRepo
	keys      *erasure.Keys
	retention string // the outbox pruner's retention, as an interval
	scrub     string // the outbox scrub statement
	now       func() time.Time
	yearEnd   FinancialYearEnd // the end of the financial year, for the retention clock
}

var (
	_ ports.CustomerEraser = (*Eraser)(nil)
	_ ports.RetentionStore = (*Eraser)(nil)
)

// NewEraser builds the eraser. outboxRetention is the outbox pruner's retention: PUBLISHED rows
// younger than it are scrubbed, older ones are the pruner's.
// yearEnd is the deployer's financial year end (the zero value means DefaultFinancialYearEnd).
func NewEraser(db *gorm.DB, keys *erasure.Keys, outboxRetention time.Duration, yearEnd FinancialYearEnd) *Eraser {
	if yearEnd == (FinancialYearEnd{}) {
		yearEnd = DefaultFinancialYearEnd
	}
	// outboxMatch is a constant over this service's own columns: the kit refuses only a Match without
	// $1, and the tests run the statement.
	scrub, _ := erasure.OutboxScrubStatement(erasure.OutboxScrubConfig{Match: outboxMatch})
	return &Eraser{
		repo: &postgresRepo{db: db, keys: keys}, keys: keys, retention: erasure.IntervalArg(outboxRetention),
		scrub: scrub, now: time.Now, yearEnd: yearEnd,
	}
}

// lockCustomer serialises the erase of a customer with the writes that check the ledger for it
// (CreateAccount): a create that read the ledger before the erase committed cannot commit its
// account after the erase looked for the customer's accounts.
func lockCustomer(tx *gorm.DB, ref string) error {
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", ref).Error
}

// erasedLocked reports whether the customer was erased (the tombstone ledger), holding the
// customer's lock until the end of the transaction. Without keys there is nothing to check.
func (r *postgresRepo) erasedLocked(tx *gorm.DB, customerID string) (bool, error) {
	if r.keys == nil {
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

// idForms are the forms of the customer id the event may carry: as given (trimmed) and canonical (a
// uuid in lower case with hyphens). Rows are stored as the creating event or request gave the id and
// no migration rewrites them (the column is text), so the erase matches the id in both forms and an
// account stored in upper case; the forms it finds are the subjects of the audit redaction, which
// matches the id as the audit trigger recorded it (PERSONAL_DATA.md 4.8, 4.13).
func idForms(customerID string) (given, canonical string) {
	given = strings.TrimSpace(customerID)
	return given, erasure.CanonicalCustomerID(given)
}

// EraseCustomer is the whole erase of one customer in one transaction. The billing account stays for
// the legal period, closed: its customer link is a tombstone id of this run and the name and
// description are neutral text. The payments stay (amounts, status, gateway reference and dates are
// accounting records): the payment method token becomes "erased", the free text is cleared, and the
// request fingerprint, which hashes the token and the text, is replaced. The audit copies are
// redacted, the outbox rows that name the customer scrubbed, the tombstone written and the
// confirmation queued in the outbox. It is idempotent: a second run finds nothing, still queues a
// confirmation (outcome nothing_found).
func (e *Eraser) EraseCustomer(ctx context.Context, customerID string) error {
	given, canonical := idForms(customerID)
	ref := e.keys.CustomerRef(given)
	tombstone := erasure.NewTombstoneID()
	// The erase is always a write of the system, whoever is in the context: a self-service deletion
	// carries the customer's own id, which must not name the rows the erase writes itself.
	return e.repo.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", systemUser).Error; err != nil {
			return err
		}
		if err := lockCustomer(tx, ref); err != nil {
			return err
		}
		// The outbox first: the match finds the account by the customer id the erase is about to replace.
		outbox, err := e.scrubOutbox(tx, canonical)
		if err != nil {
			return err
		}
		var found []struct{ ID, CustomerID string }
		if err := tx.Raw(`SELECT id::text AS id, customer_id FROM billing_accounts
			WHERE customer_id IN (?, ?) OR lower(customer_id) = ? ORDER BY id FOR UPDATE`, given, canonical, canonical).
			Scan(&found).Error; err != nil {
			return err
		}
		accountIDs, subjects := make([]string, 0, len(found)), []string{canonical, given}
		for _, f := range found {
			accountIDs = append(accountIDs, f.ID)
			subjects = append(subjects, f.CustomerID)
		}
		payments, consents, accounts, err := anonymise(tx, accountIDs, tombstone)
		if err != nil {
			return err
		}
		// After the data change: the audit trigger copied the old rows on the update. The audit
		// copies of an account are found by the customer id, those of its payments by the account id.
		var audit int64
		for _, subject := range dedupe(append(subjects, accountIDs...)) {
			var n int64
			if err := tx.Raw(erasure.AuditRedactSQL, subject, tombstone).Scan(&n).Error; err != nil {
				return err
			}
			audit += n
		}
		if err := tx.Exec(erasure.LedgerInsertSQL, ref).Error; err != nil {
			return err
		}
		counts := map[string]int64{countAccounts: accounts, countPayments: payments, countConsents: consents, countAudit: audit, countOutbox: outbox}
		outcome := erasure.OutcomeNothingFound
		if accounts+payments+consents+audit+outbox > 0 {
			outcome = erasure.OutcomeErased
		}
		return e.confirm(tx, ctx, given, outcome, counts)
	})
}

// dedupe drops the repeats of a list of subjects, keeping the order.
func dedupe(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := in[:0:0]
	for _, v := range in {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// anonymise replaces the personal columns of the accounts, of their payments and of their consents and reports how many
// rows it changed.
func anonymise(tx *gorm.DB, accountIDs []string, tombstone string) (payments, consents, accounts int64, err error) {
	if len(accountIDs) == 0 {
		return 0, 0, 0, nil
	}
	pay := tx.Exec(`UPDATE payments SET payment_method_id = ?, name = '', description = '',
		request_hash = encode(sha256(convert_to('erased:' || id::text, 'UTF8')), 'hex'), updated_at = now()
		WHERE account_id IN ?`, erasedPaymentMethod, accountIDs)
	if pay.Error != nil {
		return 0, 0, 0, pay.Error
	}
	// The consents stay as the proof of what the customer agreed (text version, times, channel, order)
	// for as long as the payments do; only the payment method token, a personal datum, goes. The
	// replacement is per row ("erased:<id>"): one shared value would make two standing consents of
	// one account (different cards, same text version and order) collide on idx_consents_standing
	// and roll the whole erasure back.
	con := tx.Exec(`UPDATE recurring_payment_consents SET payment_method_ref = ? || ':' || id::text, updated_at = now() WHERE account_id IN ?`,
		erasedPaymentMethod, accountIDs)
	if con.Error != nil {
		return 0, 0, 0, con.Error
	}
	acc := tx.Exec(`UPDATE billing_accounts SET customer_id = ?, name = ?, description = '', name_derived = false,
		state = 'closed', erased_at = now(), updated_at = now() WHERE id IN ?`, tombstone, erasedAccountName, accountIDs)
	return pay.RowsAffected, con.RowsAffected, acc.RowsAffected, acc.Error
}

// scrubOutbox removes the personal data from the outbox rows that name the customer: the stored
// headers (the acting user) first, then the payload with the kit's statement, which also moves a row
// still waiting to be relayed to DEAD so the relay never publishes the empty body.
func (e *Eraser) scrubOutbox(tx *gorm.DB, customerID string) (int64, error) {
	if err := tx.Exec(`UPDATE outbox_events SET headers = NULL WHERE headers IS NOT NULL AND (`+
		strings.ReplaceAll(outboxMatch, "$1", "?")+`)`, customerID, customerID).Error; err != nil {
		return 0, err
	}
	res := tx.Exec(e.scrub, customerID, e.retention)
	return res.RowsAffected, res.Error
}

// confirm queues evt.privacy.customer.erased (docs/interfaces/customer-erasure.json) in the outbox, in
// the erase transaction; the relay publishes it to privacy.events. The row keeps the correlation id
// and never a user: the context of a self-service erase may hold the data subject's own id.
func (e *Eraser) confirm(tx *gorm.DB, ctx context.Context, customerID string, outcome erasure.Outcome, counts map[string]int64) error {
	now := e.now()
	c, err := erasure.NewConfirmation(e.keys, ServiceName, customerID, outcome, now, counts)
	if err != nil {
		return err
	}
	payload, _ := c.Payload() // fails only for what NewConfirmation just validated
	headers := map[string]string{}
	if id, ok := ctx.Value(rabbitmq.ContextKeyCorrelationID).(string); ok && id != "" {
		headers[rabbitmq.HeaderCorrelationID] = id
	}
	storedHeaders, _ := json.Marshal(headers)
	return tx.Create(&OutboxEventModel{
		ID: uuid.NewString(), RoutingKey: erasure.ConfirmationRoutingKey, Payload: payload,
		Headers: storedHeaders, Status: StatusPending, CreatedAt: now.UTC(),
	}).Error
}

// PurgeErased implements ports.RetentionStore (PERSONAL_DATA.md 4.7: payment records and the closed
// billing account are kept 7 years from the end of the financial year of issue). A payment of an
// anonymised account goes when the financial year that holds its payment date (the year end is the
// deployer's, see FinancialYearEnd) ended retentionMonths ago; an
// anonymised account goes once it has no payment left and was created retentionMonths ago. The
// deletes are audited as the system user; the rows they copy are anonymised already.
func (e *Eraser) PurgeErased(ctx context.Context, retentionMonths int) (ports.RetentionResult, error) {
	var res ports.RetentionResult
	// The clock is read here in UTC; the payment cutoff is a timestamptz, the account one a UTC timestamp.
	now := e.now().UTC()
	err := e.repo.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", systemUser).Error; err != nil {
			return err
		}
		pay := tx.Exec(`DELETE FROM payments p USING billing_accounts a WHERE p.account_id = a.id AND a.erased_at IS NOT NULL
			AND `+e.yearEnd.purgeAtSQL()+` <= CAST(@now AS timestamptz)`,
			append(e.yearEnd.purgeArgs(retentionMonths), sql.Named("now", now))...)
		if pay.Error != nil {
			return pay.Error
		}
		acc := tx.Exec(`DELETE FROM billing_accounts a WHERE a.erased_at IS NOT NULL
			AND a.created_at + make_interval(months => ?) <= ?
			AND NOT EXISTS (SELECT 1 FROM payments p WHERE p.account_id = a.id)`, retentionMonths, now)
		res = ports.RetentionResult{Payments: pay.RowsAffected, Accounts: acc.RowsAffected}
		return acc.Error
	})
	if err != nil {
		return ports.RetentionResult{}, fmt.Errorf("db purge erased accounts failed: %w", err)
	}
	return res, nil
}
