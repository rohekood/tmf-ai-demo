package repository

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/core/domain"
	"tmf/services/pocv/internal/core/ports"
)

// ServiceName is the name this service confirms an erase under (evt.privacy.customer.erased).
const ServiceName = "pocv"

// The tables the confirmation counts.
const (
	countSagas     = "saga_instances"
	countPending   = "saga_instances_pending"
	countTokens    = "saga_payment_method_tokens"
	countAudit     = "audit.logged_actions"
	countOutbox    = "outbox_events"
	redactedOutbox = `'{"redacted": true}'::jsonb`
)

// terminalSQL lists the statuses of a finished saga (domain.SagaStatus.IsTerminal): a test pins it.
const terminalSQL = `('COMPLETED', 'FAILED', 'TIMED_OUT')`

// outboxMatch is the outbox rows that name the customer and belong to a saga that is over (or to no
// saga). The commands of a saga still running are left: the saga finishes first (PERSONAL_DATA.md
// s.4.5) and needs them; its rows are scrubbed when it ends (see lateErase). The compensation
// commands name no customer, so no match ever stops one.
const outboxMatch = `outbox_events.payload->>'customerId' = $1 AND NOT EXISTS (
	SELECT 1 FROM saga_instances s
	WHERE s.id::text = outbox_events.payload->>'sagaId' AND s.status NOT IN ` + terminalSQL + `)`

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
//
// The eraser's handle has gorm's logger switched off: gorm logs a failed statement with its
// arguments interpolated, which would put the customer's id into the log of a failed erase
// (docs/architecture/PERSONAL_DATA.md s.4.11: no direct identifiers in logs). The error that is
// returned (and dead-lettered or retried) is the driver's and names no customer either.
func NewEraser(db *gorm.DB, keys *erasure.Keys, outboxRetention time.Duration) *Eraser {
	// The configuration is constants that name this service's own columns: the kit refuses only a
	// Match without $1 or an identifier that is not plain, and the tests run the statement.
	scrub, _ := erasure.OutboxScrubStatement(erasure.OutboxScrubConfig{Match: outboxMatch})
	return &Eraser{
		db: db.Session(&gorm.Session{Logger: logger.Discard}), keys: keys,
		retention: erasure.IntervalArg(outboxRetention), scrub: scrub, now: time.Now,
	}
}

// lockCustomer serialises the erase of a customer with the writes that check the ledger for it: a
// saga created for the customer cannot commit between the erase looking for the customer's sagas and
// writing the tombstone. Only a write that holds no saga row lock takes it (Create); Update relies on
// the row lock, so the two never wait for each other in opposite orders.
func lockCustomer(tx *gorm.DB, ref string) error {
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", ref).Error
}

// sagaCustomer is the customer a saga belongs to: its own column, else the customer on the cart
// snapshot (the checkout does not fill the column). Empty when it has none.
func sagaCustomer(s *domain.SagaInstance) string {
	if s.CustomerID != nil && *s.CustomerID != "" {
		return *s.CustomerID
	}
	var cart struct {
		CustomerID string `json:"customerId"`
	}
	_ = json.Unmarshal(s.Payload, &cart)
	return cart.CustomerID
}

// erasedCustomer reports whether the saga's customer was erased (the tombstone ledger). A saga
// without a customer, or one already anonymised (its link is a tombstone id), has nothing to check.
// lock holds the customer's advisory lock until the end of the transaction.
func (r *SagaRepository) erasedCustomer(tx *gorm.DB, s *domain.SagaInstance, lock bool) (bool, error) {
	customer := sagaCustomer(s)
	if r.keys == nil || customer == "" || erasure.IsTombstoneID(customer) {
		return false, nil
	}
	ref := r.keys.CustomerRef(customer)
	if lock {
		if err := lockCustomer(tx, ref); err != nil {
			return false, err
		}
	}
	var erased bool
	if err := tx.Raw(erasure.LedgerCheckSQL, ref).Scan(&erased).Error; err != nil {
		return false, err
	}
	return erased, nil
}

// late is a saga that is anonymised as it reaches its end, after its customer was erased.
type late struct {
	sagaID, customer, tombstone string
}

// lateErase anonymises dao, the row about to be saved, when the saga ended and its customer was
// erased while it ran (PERSONAL_DATA.md s.4.5). The returned value finishes the job on the same
// transaction once the row and its events are written; nil when nothing is to be done.
func (r *SagaRepository) lateErase(tx *gorm.DB, s *domain.SagaInstance, dao *SagaTable) (*late, error) {
	if !s.Status.IsTerminal() {
		return nil, nil
	}
	erased, err := r.erasedCustomer(tx, s, false)
	if err != nil || !erased {
		return nil, err
	}
	l := &late{sagaID: s.ID, customer: sagaCustomer(s), tombstone: erasure.NewTombstoneID()}
	dao.CustomerID = &l.tombstone
	dao.UserID = ""
	dao.Payload = domain.AnonymisePayload(dao.Payload, l.tombstone)
	dao.History = domain.AnonymiseHistory(dao.History)
	dao.PaymentMethodToken = nil
	return l, nil
}

// finish scrubs what names the customer around the saga: the payload of its outbox rows that carry
// the customer (a waiting one is never relayed), the user the events of the saga would be relayed
// for, and the audit copies of the saga. The compensation commands, which name no customer, are not
// touched and are relayed as before.
func (l *late) finish(tx *gorm.DB) error {
	// The users first: the rows are found by the saga id in their payload, which the scrub removes.
	if err := stripUsers(tx, "payload->>'sagaId' = ?", l.sagaID); err != nil {
		return err
	}
	if err := tx.Exec(`UPDATE outbox_events
		SET payload = `+redactedOutbox+`,
		    status = CASE WHEN status IN ('PENDING', 'FAILED') THEN 'DEAD' ELSE status END
		WHERE payload->>'sagaId' = ? AND jsonb_exists(payload, 'customerId') AND payload <> `+redactedOutbox, l.sagaID).Error; err != nil {
		return err
	}
	for _, subject := range []string{l.customer, l.sagaID} {
		if err := tx.Exec(erasure.AuditRedactSQL, subject, l.tombstone).Error; err != nil {
			return err
		}
	}
	return nil
}

// stripUsers removes the user of the outbox rows that match where (the identity the relay would
// publish them for); the correlation id stays. It returns through err only.
func stripUsers(tx *gorm.DB, where string, args ...any) error {
	_, err := stripUsersCount(tx, where, args...)
	return err
}

func stripUsersCount(tx *gorm.DB, where string, args ...any) (int64, error) {
	args = append([]any{rabbitmq.HeaderUser, rabbitmq.HeaderUserID, rabbitmq.HeaderUser, rabbitmq.HeaderUserID}, args...)
	res := tx.Exec(`UPDATE outbox_events SET headers = headers - ?::text - ?::text
		WHERE headers IS NOT NULL AND (jsonb_exists(headers, ?::text) OR jsonb_exists(headers, ?::text)) AND `+where, args...)
	return res.RowsAffected, res.Error
}

// EraseCustomer is the whole erase of one customer in one transaction: it anonymises the customer's
// finished sagas (the cart snapshot keeps what was sold and its price, the customer link becomes a
// tombstone id of this run), clears the payment token of the sagas still running (which then fail
// their payment step and compensate, and are anonymised when they end), scrubs the outbox rows that
// name the customer, redacts the audit copies, writes the tombstone and queues the confirmation. It
// is idempotent: a second run finds nothing, still writes a confirmation (outcome nothing_found).
func (e *Eraser) EraseCustomer(ctx context.Context, customerID string) error {
	if err := erasure.ValidateCustomerID(customerID); err != nil {
		return err
	}
	customerID = erasure.CanonicalCustomerID(customerID)
	ref := e.keys.CustomerRef(customerID)
	tombstone := erasure.NewTombstoneID()
	// The erase is always a write of the system, whoever is in the context: a self-service deletion
	// carries the customer's own id, which must not name the rows the erase writes itself.
	return e.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := SetAuditUser(tx, SystemUser); err != nil {
			return err
		}
		if err := lockCustomer(tx, ref); err != nil {
			return err
		}
		counts := map[string]int64{}
		// The customer's sagas are locked first: a reply that is committing as the erase runs
		// finishes before the erase decides which sagas are over, and a reply that waits sees the
		// tombstone (lateErase).
		var sagas []SagaTable
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("customer_id = ? OR payload->>'customerId' = ?", customerID, customerID).Find(&sagas).Error; err != nil {
			return err
		}
		var over, running []SagaTable
		for _, s := range sagas {
			if domain.SagaStatus(s.Status).IsTerminal() {
				over = append(over, s)
			} else {
				running = append(running, s)
			}
		}
		counts[countPending] = int64(len(running))

		outbox, err := e.scrubOutbox(tx, customerID, over)
		if err != nil {
			return err
		}
		counts[countOutbox] = outbox
		if counts[countTokens], err = clearTokens(tx, running); err != nil {
			return err
		}
		if err := anonymise(tx, over, tombstone); err != nil {
			return err
		}
		counts[countSagas] = int64(len(over))

		// After the data change: the audit trigger copied the old rows on the updates. A saga whose
		// customer is only on the cart snapshot is found by its own id.
		subjects := []string{customerID}
		for _, s := range over {
			subjects = append(subjects, s.ID)
		}
		for _, subject := range subjects {
			var audit int64
			if err := tx.Raw(erasure.AuditRedactSQL, subject, tombstone).Scan(&audit).Error; err != nil {
				return err
			}
			counts[countAudit] += audit
		}
		if err := tx.Exec(erasure.LedgerInsertSQL, ref).Error; err != nil {
			return err
		}
		outcome := erasure.OutcomeNothingFound
		if counts[countSagas]+counts[countTokens]+counts[countAudit]+counts[countOutbox] > 0 {
			outcome = erasure.OutcomeErased
		}
		return e.confirm(tx, customerID, outcome, counts)
	})
}

// scrubOutbox scrubs the outbox rows that name the customer (kit statement: payload, and a waiting
// row becomes DEAD), a row a relay skipped as stale, and the user of the rows of the finished sagas.
// It returns the rows it changed.
func (e *Eraser) scrubOutbox(tx *gorm.DB, customerID string, over []SagaTable) (int64, error) {
	// The users first: the rows of a saga are found by the saga id in their payload, which the
	// scrub below removes from the rows that name the customer.
	var total int64
	if len(over) > 0 {
		ids := make([]string, len(over))
		for i, s := range over {
			ids[i] = s.ID
		}
		stripped, err := stripUsersCount(tx, "payload->>'sagaId' IN ?", ids)
		if err != nil {
			return 0, err
		}
		total = stripped
	}
	scrubbed := tx.Exec(e.scrub, customerID, e.retention)
	if scrubbed.Error != nil {
		return 0, scrubbed.Error
	}
	stale := tx.Exec(`UPDATE outbox_events SET payload = `+redactedOutbox+`
		WHERE status = 'SKIPPED_STALE' AND payload <> `+redactedOutbox+` AND (`+outboxMatch+`)`, customerID)
	if stale.Error != nil {
		return 0, stale.Error
	}
	return total + scrubbed.RowsAffected + stale.RowsAffected, nil
}

// clearTokens removes the payment method token of the sagas still running: the customer is erased,
// so their payment step is not attempted (it fails for the missing token and the saga compensates).
func clearTokens(tx *gorm.DB, running []SagaTable) (int64, error) {
	if len(running) == 0 {
		return 0, nil
	}
	ids := make([]string, len(running))
	for i, s := range running {
		ids[i] = s.ID
	}
	res := tx.Model(&SagaTable{}).Where("id IN ? AND payment_method_token IS NOT NULL", ids).
		UpdateColumn("payment_method_token", gorm.Expr("NULL"))
	return res.RowsAffected, res.Error
}

// anonymise replaces the customer link of the finished sagas by the tombstone id, empties the user,
// keeps the cart snapshot and the history only as far as the whitelists say, and drops any token.
func anonymise(tx *gorm.DB, over []SagaTable, tombstone string) error {
	for _, s := range over {
		err := tx.Model(&SagaTable{}).Where("id = ?", s.ID).UpdateColumns(map[string]any{
			"customer_id":          tombstone,
			"user_id":              "",
			"payload":              domain.AnonymisePayload(s.Payload, tombstone),
			"history":              domain.AnonymiseHistory(s.History),
			"payment_method_token": gorm.Expr("NULL"),
		}).Error
		if err != nil {
			return err
		}
	}
	return nil
}

// confirm queues evt.privacy.customer.erased (docs/interfaces/customer-erasure.json) in the outbox,
// in the erase transaction; the relay publishes it to privacy.events. The row has no headers, so it
// names no user.
func (e *Eraser) confirm(tx *gorm.DB, customerID string, outcome erasure.Outcome, counts map[string]int64) error {
	now := e.now()
	c, err := erasure.NewConfirmation(e.keys, ServiceName, customerID, outcome, now, counts)
	if err != nil {
		return err
	}
	payload, _ := c.Payload() // fails only for what NewConfirmation just validated
	return tx.Create(&OutboxTable{
		ID: uuid.NewString(), Topic: erasure.ConfirmationRoutingKey, Payload: json.RawMessage(payload),
		Status: StatusPending, CreatedAt: now.UTC(),
	}).Error
}
