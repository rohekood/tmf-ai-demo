// Package repository is the PostgreSQL adapter of ports.Repository.
package repository

import (
	"context"
	"errors"
	"fmt"

	"tmf/pkg/audituser"
	"tmf/services/account-payment/internal/core/domain"
	"tmf/services/account-payment/internal/core/ports"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// systemUser is the audit identity of a write that carries no user.
var systemUser = audituser.SystemUser("account-payment")

type postgresRepo struct{ db *gorm.DB }

// NewRepository returns the PostgreSQL repository.
func NewRepository(db *gorm.DB) ports.Repository { return &postgresRepo{db: db} }

func accountRow(a domain.Account) AccountTable {
	return AccountTable{
		ID: a.ID, CustomerID: a.CustomerID, Name: a.Name, Description: a.Description, State: a.State,
		CreatedAt: a.CreatedAt, UpdatedAt: a.UpdatedAt,
	}
}

func (row AccountTable) domain() domain.Account {
	return domain.Account{
		ID: row.ID, CustomerID: row.CustomerID, Name: row.Name, Description: row.Description, State: row.State,
		CreatedAt: row.CreatedAt.UTC(), UpdatedAt: row.UpdatedAt.UTC(),
	}
}

func paymentRow(p domain.Payment) PaymentTable {
	return PaymentTable{
		ID: p.ID, AccountID: p.AccountID, IdempotencyKey: p.IdempotencyKey, RequestHash: p.RequestHash,
		Name: p.Name, Description: p.Description, PaymentMethodID: p.PaymentMethodID, Currency: p.Currency,
		AmountMinor: p.AmountMinor, Status: p.Status, GatewayReference: p.GatewayReference,
		DeclineReason: p.DeclineReason, PaymentDate: p.PaymentDate, CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
	}
}

func (row PaymentTable) domain() domain.Payment {
	return domain.Payment{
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
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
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

func (r *postgresRepo) CreateAccount(ctx context.Context, a domain.Account) error {
	row := accountRow(a)
	inserted, err := r.insertIgnoringConflict(ctx, &row, "customer_id")
	if err != nil {
		return fmt.Errorf("db create account failed: %w", err)
	}
	if !inserted {
		return domain.ErrAccountExists
	}
	return nil
}

func (r *postgresRepo) GetAccount(ctx context.Context, id string) (domain.Account, error) {
	var row AccountTable
	err := r.db.WithContext(ctx).First(&row, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.Account{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Account{}, fmt.Errorf("db get account failed: %w", err)
	}
	return row.domain(), nil
}

func (r *postgresRepo) ListAccounts(ctx context.Context, customerID string, offset, limit int) ([]domain.Account, error) {
	q := r.db.WithContext(ctx).Order("created_at DESC, id").Offset(offset).Limit(limit)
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

// WithPaymentLock holds a transaction-level advisory lock on a 64-bit hash of (account, key)
// while fn runs; the transaction does nothing else, so it commits (or is rolled back by a dead
// connection) and releases the lock whatever fn does. fn gets the caller's ctx and uses the pool
// for its own statements.
func (r *postgresRepo) WithPaymentLock(ctx context.Context, accountID, key string, fn func(ctx context.Context) error) error {
	var fnErr error
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", accountID+"/"+key).Error; err != nil {
			return fmt.Errorf("db payment lock failed: %w", err)
		}
		fnErr = fn(ctx)
		return nil
	})
	if err != nil {
		return err
	}
	return fnErr
}

func (r *postgresRepo) GetPayment(ctx context.Context, id string) (domain.Payment, error) {
	return r.findPayment(ctx, "id = ?", id)
}

func (r *postgresRepo) GetPaymentByKey(ctx context.Context, accountID, key string) (domain.Payment, error) {
	return r.findPayment(ctx, "account_id = ? AND idempotency_key = ?", accountID, key)
}

func (r *postgresRepo) findPayment(ctx context.Context, query string, args ...any) (domain.Payment, error) {
	var row PaymentTable
	err := r.db.WithContext(ctx).First(&row, append([]any{query}, args...)...).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.Payment{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Payment{}, fmt.Errorf("db get payment failed: %w", err)
	}
	return row.domain(), nil
}

func (r *postgresRepo) ListPayments(ctx context.Context, accountID string, offset, limit int) ([]domain.Payment, error) {
	q := r.db.WithContext(ctx).Order("created_at DESC, id").Offset(offset).Limit(limit)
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
