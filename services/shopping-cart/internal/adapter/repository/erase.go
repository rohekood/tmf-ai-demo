package repository

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/shopping-cart/internal/core/domain"
	"tmf/services/shopping-cart/internal/core/ports"
)

// ServiceName is the name this service confirms an erase under (evt.privacy.customer.erased).
const ServiceName = "shopping-cart"

// The tables the confirmation counts.
const (
	countCarts     = "carts"
	countCartItems = "cart_items"
	countAudit     = "audit.logged_actions"
	countOutbox    = "outbox_events"
)

// customerLockClass is the first key of the advisory lock that serialises the erase of a customer with
// the writes that check the ledger for it. The cart locks use the single-key form
// pg_advisory_xact_lock(hashtextextended(cartId, 0)) and that form must stay unique to them (see the
// key-space note above WithCartLock), so this lock uses the two-key form with a class of its own.
const customerLockClass int32 = 0x47445052 // "GDPR"

// lockCustomer holds the customer's lock until the end of the transaction. ref is the customer_ref.
func lockCustomer(tx *gorm.DB, ref string) error {
	return tx.Exec("SELECT pg_advisory_xact_lock(?, hashtext(?))", customerLockClass, ref).Error
}

// ledgerHas reports whether the customer_ref is in the tombstone ledger; a blank ref is never there.
func ledgerHas(tx *gorm.DB, ref string) (bool, error) {
	if ref == "" {
		return false, nil
	}
	var erased bool
	if err := tx.Raw(erasure.LedgerCheckSQL, ref).Scan(&erased).Error; err != nil {
		return false, err
	}
	return erased, nil
}

// ref is the customer_ref of an id; blank for a blank id.
func (r *postgresCartRepo) ref(id string) string {
	if id == "" {
		return ""
	}
	return r.keys.CustomerRef(id)
}

// actingUser is the user the message being handled came from: the consumed X-User-ID, else the
// BFF's user (the same two keys outboxHeaders stores).
func actingUser(ctx context.Context) string {
	if user, _ := ctx.Value(rabbitmq.ContextKeyUserID).(string); user != "" {
		return user
	}
	user, _ := ctx.Value(rabbitmq.ContextKeyUser).(string)
	return user
}

// anonymousCtx returns ctx without the acting user, so the outbox headers built from it carry the
// correlation id only.
func anonymousCtx(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyUserID, "")
	return context.WithValue(ctx, rabbitmq.ContextKeyUser, "")
}

// guard is the ledger check of every write that could recreate or touch an erased customer's data
// (docs/architecture/PERSONAL_DATA.md s.4.5). It runs inside the write's transaction, before the
// first write, and holds the customers' locks until the transaction ends, so a write cannot commit
// between the erase reading the customer's carts and committing the tombstone. The locks are taken in
// the order of their refs, so two writes that name two customers each cannot deadlock on them.
//
//   - customerGone: customerID (the customer the cart belongs to) was erased. The caller writes
//     nothing: a cart is operational data (D2), dropped and not anonymised.
//   - actorGone: the acting user (X-User-ID or user) was erased. A write for somebody else's cart (or
//     for none) may go ahead, but as a write of the system: the transaction's audit identity is
//     switched to system.shopping-cart and the returned ctx has no user, so the audit row and the
//     outbox headers name nobody. No later erase delivery would scrub them, because the payload
//     does not name the erased user. A write addressed to that user has nobody left to reach and is
//     dropped by the caller.
func (r *postgresCartRepo) guard(ctx context.Context, tx *gorm.DB, customerID string) (_ context.Context, customerGone, actorGone bool, _ error) {
	if r.keys == nil {
		return ctx, false, false, nil
	}
	customerRef, actorRef := r.ref(customerID), r.ref(actingUser(ctx))
	refs := slices.DeleteFunc([]string{customerRef, actorRef}, func(ref string) bool { return ref == "" })
	slices.Sort(refs)
	for _, ref := range slices.Compact(refs) {
		if err := lockCustomer(tx, ref); err != nil {
			return ctx, false, false, err
		}
	}
	customerGone, err := ledgerHas(tx, customerRef)
	if err != nil || customerGone {
		return ctx, customerGone, false, err
	}
	actorGone, err = ledgerHas(tx, actorRef)
	if err != nil || !actorGone {
		return ctx, false, false, err
	}
	if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", systemUser).Error; err != nil {
		return ctx, false, false, err
	}
	return anonymousCtx(ctx), false, true, nil
}

// Eraser erases a customer from the service's tables (docs/architecture/PERSONAL_DATA.md s.4.6).
type Eraser struct {
	repo      *postgresCartRepo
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
	scrub, _ := erasure.OutboxScrubStatement(erasure.OutboxScrubConfig{Match: "payload->>'customerId' = $1"})
	return &Eraser{
		repo: &postgresCartRepo{db: db, keys: keys}, retention: erasure.IntervalArg(outboxRetention),
		scrub: scrub, now: time.Now,
	}
}

// EraseCustomer is the whole erase of one customer in one transaction: it deletes the customer's
// carts and their items (operational data, no retention duty), redacts the audit copies, scrubs the
// outbox rows that name the customer, writes the tombstone and queues the confirmation. It is
// idempotent: a second run finds nothing and still writes a confirmation (outcome nothing_found).
func (e *Eraser) EraseCustomer(ctx context.Context, customerID string) error {
	// One canonical form of a uuid id (lower case, hyphenated) for the ledger ref and for every
	// statement: the carts column is a uuid, and the audit trigger records user_name and the data as
	// stored, so an id in another form would match neither (PERSONAL_DATA.md 4.13).
	customerID = erasure.CanonicalCustomerID(customerID)
	ref := e.repo.keys.CustomerRef(customerID)
	tombstone := erasure.NewTombstoneID()
	// The erase is always a write of the system, whoever is in the context: a self-service deletion
	// carries the customer's own id, which redact_subject would pseudonymise in the earlier rows but
	// not in the erase's own, so the identity is set before any statement. The confirmation row
	// carries the correlation id and no user.
	var counts map[string]int64
	err := e.repo.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", systemUser).Error; err != nil {
			return err
		}
		if err := lockCustomer(tx, ref); err != nil {
			return err
		}
		carts, items, cartIDs, err := e.deleteCarts(tx, customerID)
		if err != nil {
			return err
		}
		audit, err := e.redactAudit(tx, customerID, tombstone, cartIDs)
		if err != nil {
			return err
		}
		outbox, err := e.scrubOutbox(tx, customerID)
		if err != nil {
			return err
		}
		if err := tx.Exec(erasure.LedgerInsertSQL, ref).Error; err != nil {
			return err
		}
		counts = map[string]int64{countCarts: carts, countCartItems: items, countAudit: audit, countOutbox: outbox}
		outcome := erasure.OutcomeNothingFound
		if carts+items+audit+outbox > 0 {
			outcome = erasure.OutcomeErased
		}
		return e.confirm(tx, anonymousCtx(ctx), customerID, outcome, counts)
	})
	if err != nil {
		return err
	}
	// Counts only: the log never names the customer.
	slog.InfoContext(ctx, "Customer erased", "carts", counts[countCarts], "cartItems", counts[countCartItems],
		"auditRows", counts[countAudit], "outboxRows", counts[countOutbox])
	return nil
}

// deleteCarts deletes the customer's carts and their items and returns how many rows went and the
// ids of the carts. The carts are read FOR UPDATE; the ledger lock already keeps every Save for the
// customer out, so the lock only orders this erase after a write that is already past its check.
func (e *Eraser) deleteCarts(tx *gorm.DB, customerID string) (carts, items int64, cartIDs []string, err error) {
	// customer_id::text: the column is a uuid, and an id from Customer Management need not be one
	// (a text comparison cannot fail on it, and never matches a cart that is not that customer's).
	err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).Model(&CartTable{}).
		Where("customer_id::text = ?", customerID).Pluck("id", &cartIDs).Error
	if err != nil || len(cartIDs) == 0 {
		return 0, 0, nil, err
	}
	res := tx.Where("cart_id IN ?", cartIDs).Delete(&CartItemTable{})
	if res.Error != nil {
		return 0, 0, nil, res.Error
	}
	items = res.RowsAffected
	res = tx.Where("id IN ?", cartIDs).Delete(&CartTable{})
	return res.RowsAffected, items, cartIDs, res.Error
}

// redactAudit redacts the audit copies after the data change (the audit trigger copied the deleted
// rows). The carts' rows are found by the customer id; a cart item has no customer column, so its
// rows are found by the id of their cart, run once per cart with the same tombstone (see the
// cart_items entry of migration 000009).
func (e *Eraser) redactAudit(tx *gorm.DB, customerID, tombstone string, cartIDs []string) (int64, error) {
	var total int64
	for _, subject := range append([]string{customerID}, cartIDs...) {
		var rows int64
		if err := tx.Raw(erasure.AuditRedactSQL, subject, tombstone).Scan(&rows).Error; err != nil {
			return 0, err
		}
		total += rows
	}
	return total, nil
}

// scrubOutbox removes the personal data from the outbox rows of the customer, in two steps. First the
// rows addressed to the customer by header (an add_failed event of a command the customer sent): the
// stored acting user goes, and a row still waiting to be relayed moves to DEAD, since nobody is left
// to tell. Then the rows whose payload names the customer (the whole cart): their headers go and the
// kit's statement replaces the payload and moves a row still waiting to DEAD, so the relay never
// publishes the empty body. It returns how many rows it changed.
func (e *Eraser) scrubOutbox(tx *gorm.DB, customerID string) (int64, error) {
	byHeader := tx.Exec(`UPDATE outbox_events
		SET headers = NULL,
		    status = CASE WHEN status IN ('PENDING', 'FAILED') THEN ? ELSE status END
		WHERE (headers->>'X-User-ID' = ? OR headers->>'user' = ?)
		  AND payload->>'customerId' IS DISTINCT FROM ?`, erasure.TerminalOutboxStatus, customerID, customerID, customerID)
	if byHeader.Error != nil {
		return 0, byHeader.Error
	}
	if err := tx.Exec("UPDATE outbox_events SET headers = NULL WHERE payload->>'customerId' = ? AND headers IS NOT NULL", customerID).Error; err != nil {
		return 0, err
	}
	byPayload := tx.Exec(e.scrub, customerID, e.retention)
	return byHeader.RowsAffected + byPayload.RowsAffected, byPayload.Error
}

// confirm queues evt.privacy.customer.erased (docs/interfaces/customer-erasure.json) in the outbox, in
// the erase transaction; the relay publishes it to privacy.events. The row carries the correlation id
// of ctx and no user.
func (e *Eraser) confirm(tx *gorm.DB, ctx context.Context, customerID string, outcome erasure.Outcome, counts map[string]int64) error {
	now := e.now()
	c, err := erasure.NewConfirmation(e.repo.keys, ServiceName, customerID, outcome, now, counts)
	if err != nil {
		return err
	}
	payload, _ := c.Payload() // fails only for what NewConfirmation just validated
	return tx.Create(&OutboxTable{
		ID: uuid.NewString(), Topic: erasure.ConfirmationRoutingKey, Payload: json.RawMessage(payload),
		Status: domain.OutboxStatusPending, CreatedAt: now.UTC(), Headers: outboxHeaders(ctx),
	}).Error
}
