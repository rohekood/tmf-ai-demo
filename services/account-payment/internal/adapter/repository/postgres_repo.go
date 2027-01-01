// Package repository is the PostgreSQL adapter of ports.Repository.
package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"tmf/pkg/audituser"
	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/account-payment/internal/core/domain"
	"tmf/services/account-payment/internal/core/ports"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// systemUser is the audit identity of a write that carries no user.
var systemUser = audituser.SystemUser("account-payment")

type postgresRepo struct {
	db   *gorm.DB
	keys *erasure.Keys
}

// Option configures NewRepository.
type Option func(*postgresRepo)

// WithErasureKeys gives the repository the keys that turn a customer id into the customer_ref of the
// tombstone ledger (PERSONAL_DATA.md 4.5). Without them the repository cannot tell that a customer
// was erased and never refuses a write for that reason: the service always passes them.
func WithErasureKeys(keys *erasure.Keys) Option { return func(r *postgresRepo) { r.keys = keys } }

// NewRepository returns the PostgreSQL repository.
func NewRepository(db *gorm.DB, opts ...Option) ports.Repository {
	r := &postgresRepo{db: db}
	for _, o := range opts {
		o(r)
	}
	return r
}

func accountRow(a domain.Account) AccountTable {
	return AccountTable{
		ID: a.ID, CustomerID: a.CustomerID, Name: a.Name, Description: a.Description, State: a.State,
		NameDerived: a.NameDerived, CreatedAt: a.CreatedAt, UpdatedAt: a.UpdatedAt,
	}
}

func (row AccountTable) domain() domain.Account {
	return domain.Account{
		ID: row.ID, CustomerID: row.CustomerID, Name: row.Name, Description: row.Description, State: row.State,
		NameDerived: row.NameDerived, CreatedAt: row.CreatedAt.UTC(), UpdatedAt: row.UpdatedAt.UTC(),
	}
}

func paymentRow(p domain.Payment) PaymentTable {
	var billID *string
	if p.BillID != "" {
		billID = &p.BillID
	}
	return PaymentTable{BillID: billID,
		ID: p.ID, AccountID: p.AccountID, IdempotencyKey: p.IdempotencyKey, RequestHash: p.RequestHash,
		Name: p.Name, Description: p.Description, PaymentMethodID: p.PaymentMethodID, Currency: p.Currency,
		AmountMinor: p.AmountMinor, Status: p.Status, GatewayReference: p.GatewayReference,
		DeclineReason: p.DeclineReason, PaymentDate: p.PaymentDate, CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
	}
}

func (row PaymentTable) domain() domain.Payment {
	var voidedAt time.Time
	if row.VoidedAt != nil {
		voidedAt = row.VoidedAt.UTC()
	}
	var refundedAt time.Time
	if row.RefundedAt != nil {
		refundedAt = row.RefundedAt.UTC()
	}
	var billID string
	if row.BillID != nil {
		billID = *row.BillID
	}
	return domain.Payment{BillID: billID, VoidedAt: voidedAt, RefundedAt: refundedAt, RefundReference: row.RefundReference,
		ID: row.ID, AccountID: row.AccountID, IdempotencyKey: row.IdempotencyKey, RequestHash: row.RequestHash,
		Name: row.Name, Description: row.Description, PaymentMethodID: row.PaymentMethodID, Currency: row.Currency,
		AmountMinor: row.AmountMinor, Status: row.Status, GatewayReference: row.GatewayReference,
		DeclineReason: row.DeclineReason, PaymentDate: row.PaymentDate.UTC(),
		CreatedAt: row.CreatedAt.UTC(), UpdatedAt: row.UpdatedAt.UTC(),
	}
}

// withAuditUser runs fn in a transaction whose first statement sets app.current_user, so the
// audit trigger attributes the writes (docs/architecture/POSTGRES_STANDARDS.md s.5).
func (r *postgresRepo) withAuditUser(ctx context.Context, fn func(tx *gorm.DB) error) error {
	user := audituser.FromContext(ctx, systemUser)
	return r.conn(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", user).Error; err != nil {
			return err
		}
		return fn(tx)
	})
}

// insertIgnoringConflict inserts row unless it violates the unique constraint on conflictColumns,
// and reports whether it was inserted.
func (r *postgresRepo) insertIgnoringConflict(ctx context.Context, row any, conflictColumns ...string) (bool, error) {
	cols := make([]clause.Column, len(conflictColumns))
	for i, c := range conflictColumns {
		cols[i] = clause.Column{Name: c}
	}
	var inserted bool
	err := r.withAuditUser(ctx, func(tx *gorm.DB) error {
		res := tx.Clauses(clause.OnConflict{Columns: cols, DoNothing: true}).Create(row)
		inserted = res.RowsAffected == 1
		return res.Error
	})
	return inserted, err
}

// CreateAccount stores the account. The ledger is read under the customer's erase lock, in the same
// transaction as the insert: an erase that committed first is seen (nothing is stored), one that
// starts later waits for this commit and then anonymises the account.
func (r *postgresRepo) CreateAccount(ctx context.Context, a domain.Account) error {
	row := accountRow(a)
	var inserted bool
	err := r.withAuditUser(ctx, func(tx *gorm.DB) error {
		erased, err := r.erasedLocked(tx, a.CustomerID)
		if err != nil {
			return err
		}
		if erased {
			return domain.ErrCustomerErased
		}
		res := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "customer_id"}}, DoNothing: true}).Create(&row)
		inserted = res.RowsAffected == 1
		return res.Error
	})
	if err != nil {
		return fmt.Errorf("db create account failed: %w", err)
	}
	if !inserted {
		return domain.ErrAccountExists
	}
	return nil
}

// RenameDerivedAccount is one conditional UPDATE, so it never overwrites a name a client chose
// and never undoes a concurrent state change (it writes only the name and updated_at).
func (r *postgresRepo) RenameDerivedAccount(ctx context.Context, customerID, name string, now time.Time) (bool, error) {
	return r.updateAccount(ctx, "rename account", "customer_id = ? AND name_derived AND name <> ?",
		[]any{customerID, name}, map[string]any{"name": name, "updated_at": now.UTC()})
}

func (r *postgresRepo) SetAccountState(ctx context.Context, customerID, state string, now time.Time) (bool, error) {
	// Closed is terminal: a late or redelivered updated event (Active, Suspended) must not reopen
	// an account the customer's deletion or closure closed; only closing itself is unconditional.
	where := "customer_id = ? AND state <> ?"
	if state != domain.AccountClosed {
		where += " AND state <> 'closed'"
	}
	return r.updateAccount(ctx, "set account state", where,
		[]any{customerID, state}, map[string]any{"state": state, "updated_at": now.UTC()})
}

// updateAccount applies set to the accounts matching where (in the audited transaction) and
// reports whether a row changed.
func (r *postgresRepo) updateAccount(ctx context.Context, what, where string, args []any, set map[string]any) (bool, error) {
	var changed bool
	err := r.withAuditUser(ctx, func(tx *gorm.DB) error {
		res := tx.Model(&AccountTable{}).Where(where, args...).Updates(set)
		changed = res.RowsAffected > 0
		return res.Error
	})
	if err != nil {
		return false, fmt.Errorf("db %s failed: %w", what, err)
	}
	return changed, nil
}

// CustomerErased reads the tombstone ledger (PERSONAL_DATA.md 4.5).
func (r *postgresRepo) CustomerErased(ctx context.Context, customerID string) (bool, error) {
	if r.keys == nil {
		return false, nil
	}
	var erased bool
	if err := r.conn(ctx).Raw(erasure.LedgerCheckSQL, r.keys.CustomerRef(customerID)).Scan(&erased).Error; err != nil {
		return false, fmt.Errorf("db check erased customer failed: %w", err)
	}
	return erased, nil
}

func (r *postgresRepo) GetAccount(ctx context.Context, id string) (domain.Account, error) {
	var row AccountTable
	err := r.conn(ctx).First(&row, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.Account{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Account{}, fmt.Errorf("db get account failed: %w", err)
	}
	return row.domain(), nil
}

// LockAccount reads the account with a shared row lock held to the end of the lock transaction, so
// a concurrent SetAccountState UPDATE of the row waits for the capture (and a capture that starts
// after the update commits reads the new state). Lock order is advisory lock, then row; the
// consumer's UPDATE takes only the row, so there is no cycle.
func (r *postgresRepo) LockAccount(ctx context.Context, id string) (domain.Account, error) {
	var row AccountTable
	err := r.conn(ctx).Clauses(clause.Locking{Strength: "SHARE"}).First(&row, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.Account{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Account{}, fmt.Errorf("db lock account failed: %w", err)
	}
	return row.domain(), nil
}

func (r *postgresRepo) ListAccounts(ctx context.Context, customerID string, offset, limit int) ([]domain.Account, error) {
	q := r.conn(ctx).Order("created_at DESC, id").Offset(offset).Limit(limit)
	if customerID != "" {
		q = q.Where("customer_id = ?", customerID)
	}
	var rows []AccountTable
	if err := q.Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("db list accounts failed: %w", err)
	}
	out := make([]domain.Account, len(rows))
	for i, row := range rows {
		out[i] = row.domain()
	}
	return out, nil
}

// SavePayment inserts the payment; the unique (account_id, idempotency_key) turns a concurrent
// second capture into a no-op, and the stored payment is read back and returned instead.
func (r *postgresRepo) SavePayment(ctx context.Context, p domain.Payment) (domain.Payment, bool, error) {
	row := paymentRow(p)
	inserted, err := r.insertIgnoringConflict(ctx, &row, "account_id", "idempotency_key")
	if err != nil {
		return domain.Payment{}, false, fmt.Errorf("db save payment failed: %w", err)
	}
	if inserted {
		return p, true, nil
	}
	existing, err := r.GetPaymentByKey(ctx, p.AccountID, p.IdempotencyKey)
	return existing, false, err
}

// txKey carries the lock transaction in the context fn receives.
type txKey struct{}

// conn is the handle for a statement: the lock transaction when ctx carries one, else the pool.
func (r *postgresRepo) conn(ctx context.Context) *gorm.DB {
	if tx, ok := ctx.Value(txKey{}).(*gorm.DB); ok {
		return tx.WithContext(ctx)
	}
	return r.db.WithContext(ctx)
}

// WithPaymentLock holds a transaction-level advisory lock on a 64-bit hash of (account, key)
// while fn runs. The transaction is the only connection a command holds: the context fn gets
// routes the repository's statements through it, so a burst of callers larger than the pool
// queues on the lock without any holder waiting for a second connection. A call made inside
// another call's fn (the saga's lock around a capture) finds the outer transaction in ctx and
// only takes its extra advisory lock on it, never opening a second transaction; the locks are
// then acquired in call order (saga, capture, account row) and all released when the outer
// transaction ends, whatever fn does (a dead connection rolls it back too). The account's length
// prefixes the hashed text, so ("a/b","c") and ("a","b/c") differ.
func (r *postgresRepo) WithPaymentLock(ctx context.Context, accountID, key string, fn func(ctx context.Context) error) error {
	if outer, ok := ctx.Value(txKey{}).(*gorm.DB); ok {
		if err := lockPayment(outer.WithContext(ctx), accountID, key); err != nil {
			return err
		}
		return fn(ctx)
	}
	var fnErr error
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockPayment(tx, accountID, key); err != nil {
			return err
		}
		fnErr = fn(context.WithValue(ctx, txKey{}, tx))
		return nil
	})
	if err != nil {
		return err
	}
	return fnErr
}

func lockPayment(tx *gorm.DB, accountID, key string) error {
	if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", fmt.Sprintf("%d:%s/%s", len(accountID), accountID, key)).Error; err != nil {
		return fmt.Errorf("db payment lock failed: %w", err)
	}
	return nil
}

func (r *postgresRepo) GetPayment(ctx context.Context, id string) (domain.Payment, error) {
	return r.findPayment(ctx, "id = ?", id)
}

func (r *postgresRepo) GetPaymentByKey(ctx context.Context, accountID, key string) (domain.Payment, error) {
	return r.findPayment(ctx, "account_id = ? AND idempotency_key = ?", accountID, key)
}

func (r *postgresRepo) findPayment(ctx context.Context, query string, args ...any) (domain.Payment, error) {
	var row PaymentTable
	err := r.conn(ctx).First(&row, append([]any{query}, args...)...).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.Payment{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Payment{}, fmt.Errorf("db get payment failed: %w", err)
	}
	return row.domain(), nil
}

func (r *postgresRepo) ListPayments(ctx context.Context, accountID string, offset, limit int) ([]domain.Payment, error) {
	q := r.conn(ctx).Order("created_at DESC, id").Offset(offset).Limit(limit)
	if accountID != "" {
		q = q.Where("account_id = ?", accountID)
	}
	var rows []PaymentTable
	if err := q.Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("db list payments failed: %w", err)
	}
	out := make([]domain.Payment, len(rows))
	for i, row := range rows {
		out[i] = row.domain()
	}
	return out, nil
}

// PaymentMethodOnFile reads the method of the account's latest payment the gateway captured: any
// status but declined (a declined payment says nothing of the method). Latest by payment date, the
// id breaking a tie, so every replica reads the same method.
func (r *postgresRepo) PaymentMethodOnFile(ctx context.Context, accountID string) (string, error) {
	var row PaymentTable
	err := r.conn(ctx).Where("account_id = ? AND status <> ?", accountID, domain.PaymentDeclined).
		Order("payment_date DESC, id").Limit(1).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", domain.ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("db get payment method on file failed: %w", err)
	}
	return row.PaymentMethodID, nil
}

// ListPaymentsByKey reads the payments with the idempotency key of any account, oldest first.
func (r *postgresRepo) ListPaymentsByKey(ctx context.Context, key string) ([]domain.Payment, error) {
	var rows []PaymentTable
	if err := r.conn(ctx).Where("idempotency_key = ?", key).Order("created_at, id").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("db list payments by key failed: %w", err)
	}
	out := make([]domain.Payment, len(rows))
	for i, row := range rows {
		out[i] = row.domain()
	}
	return out, nil
}

// VoidPayment is one conditional UPDATE (done -> voided), so concurrent voids change the row once.
func (r *postgresRepo) VoidPayment(ctx context.Context, id string, now time.Time) (bool, error) {
	var changed bool
	err := r.withAuditUser(ctx, func(tx *gorm.DB) error {
		res := tx.Model(&PaymentTable{}).Where("id = ? AND status = ?", id, domain.PaymentDone).
			Updates(map[string]any{"status": domain.PaymentVoided, "voided_at": now.UTC(), "updated_at": now.UTC()})
		changed = res.RowsAffected > 0
		return res.Error
	})
	if err != nil {
		return false, fmt.Errorf("db void payment failed: %w", err)
	}
	return changed, nil
}

// RefundPayment is one conditional UPDATE (done -> refunded), so concurrent refunds change the row once.
func (r *postgresRepo) RefundPayment(ctx context.Context, id, refundReference string, now time.Time) (bool, error) {
	var changed bool
	err := r.withAuditUser(ctx, func(tx *gorm.DB) error {
		res := tx.Model(&PaymentTable{}).Where("id = ? AND status = ?", id, domain.PaymentDone).
			Updates(map[string]any{"status": domain.PaymentRefunded, "refunded_at": now.UTC(),
				"refund_reference": refundReference, "updated_at": now.UTC()})
		changed = res.RowsAffected > 0
		return res.Error
	})
	if err != nil {
		return false, fmt.Errorf("db refund payment failed: %w", err)
	}
	return changed, nil
}

// RecordVoid inserts the key unless it is there, so a repeated void records nothing new.
func (r *postgresRepo) RecordVoid(ctx context.Context, key, reason string, now time.Time) error {
	row := PaymentVoidTable{IdempotencyKey: key, Reason: reason, VoidedAt: now.UTC()}
	if _, err := r.insertIgnoringConflict(ctx, &row, "idempotency_key"); err != nil {
		return fmt.Errorf("db record void failed: %w", err)
	}
	return nil
}

// IsVoided reports whether a void was recorded for the key.
func (r *postgresRepo) IsVoided(ctx context.Context, key string) (bool, error) {
	var n int64
	if err := r.conn(ctx).Model(&PaymentVoidTable{}).Where("idempotency_key = ?", key).Count(&n).Error; err != nil {
		return false, fmt.Errorf("db check void failed: %w", err)
	}
	return n > 0, nil
}

// SaveOutboxEvent writes the event as a PENDING outbox row on the lock transaction in ctx, so it
// commits or rolls back with the change it announces; without one it fails with
// ports.ErrNoTransaction, because a row on the bare pool could outlive a rollback of that change
// (or be missing after its commit). Only the acting user and the correlation id are stored: the
// caller's credentials never are (a token at rest in outbox_events could be replayed by anyone with
// database access while it is valid). The relay re-attaches them as X-User-ID and X-Correlation-ID.
func (r *postgresRepo) SaveOutboxEvent(ctx context.Context, routingKey string, event any) error {
	if _, ok := ctx.Value(txKey{}).(*gorm.DB); !ok {
		return ports.ErrNoTransaction
	}
	// A body of plain strings and maps: marshalling cannot fail.
	payload, _ := json.Marshal(event)
	headers := map[string]string{}
	if user := audituser.FromContext(ctx, ""); user != "" {
		headers[rabbitmq.HeaderUserID] = user
	}
	if id, ok := ctx.Value(rabbitmq.ContextKeyCorrelationID).(string); ok && id != "" {
		headers[rabbitmq.HeaderCorrelationID] = id
	}
	storedHeaders, _ := json.Marshal(headers)
	row := OutboxEventModel{RoutingKey: routingKey, Payload: payload, Headers: storedHeaders, Status: StatusPending}
	if err := r.conn(ctx).Create(&row).Error; err != nil {
		return fmt.Errorf("db save outbox event failed: %w", err)
	}
	return nil
}
