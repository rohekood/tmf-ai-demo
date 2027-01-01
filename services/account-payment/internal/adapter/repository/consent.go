package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tmf/services/account-payment/internal/core/domain"
)

func (row ConsentTable) domain() domain.Consent {
	var withdrawn time.Time
	if row.WithdrawnAt != nil {
		withdrawn = row.WithdrawnAt.UTC()
	}
	return domain.Consent{ID: row.ID, AccountID: row.AccountID, PaymentMethodRef: row.PaymentMethodRef,
		TextVersion: row.TextVersion, Channel: row.Channel, OrderID: row.OrderID,
		GivenAt: row.GivenAt.UTC(), WithdrawnAt: withdrawn}
}

// SaveConsent inserts the consent; the unique index of the standing agreements (account, method, text
// version, order) turns a repeat of a consent that still stands into a no-op, and the standing one is
// read back and returned instead.
func (r *postgresRepo) SaveConsent(ctx context.Context, c domain.Consent) (domain.Consent, bool, error) {
	row := ConsentTable{ID: c.ID, AccountID: c.AccountID, PaymentMethodRef: c.PaymentMethodRef, TextVersion: c.TextVersion,
		Channel: c.Channel, OrderID: c.OrderID, GivenAt: c.GivenAt, CreatedAt: c.GivenAt, UpdatedAt: c.GivenAt}
	var inserted bool
	err := r.withAuditUser(ctx, func(tx *gorm.DB) error {
		res := tx.Clauses(clause.OnConflict{
			Columns:     []clause.Column{{Name: "account_id"}, {Name: "payment_method_ref"}, {Name: "text_version"}, {Name: "order_id"}},
			TargetWhere: clause.Where{Exprs: []clause.Expression{clause.Expr{SQL: "withdrawn_at IS NULL"}}},
			DoNothing:   true,
		}).Create(&row)
		inserted = res.RowsAffected == 1
		return res.Error
	})
	if err != nil {
		return domain.Consent{}, false, fmt.Errorf("db save consent failed: %w", err)
	}
	if inserted {
		return c, true, nil
	}
	var existing ConsentTable
	err = r.conn(ctx).Where(`account_id = ? AND payment_method_ref = ? AND text_version = ? AND order_id = ? AND withdrawn_at IS NULL`,
		c.AccountID, c.PaymentMethodRef, c.TextVersion, c.OrderID).First(&existing).Error
	if err != nil {
		// The standing consent was withdrawn between the insert and this read: the caller records again.
		return domain.Consent{}, false, fmt.Errorf("db read standing consent failed: %w", err)
	}
	return existing.domain(), false, nil
}

func (r *postgresRepo) GetConsent(ctx context.Context, id string) (domain.Consent, error) {
	var row ConsentTable
	err := r.conn(ctx).First(&row, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.Consent{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Consent{}, fmt.Errorf("db get consent failed: %w", err)
	}
	return row.domain(), nil
}

func (r *postgresRepo) ListConsents(ctx context.Context, accountID string, offset, limit int) ([]domain.Consent, error) {
	q := r.conn(ctx).Order("given_at DESC, id").Offset(offset).Limit(limit)
	if accountID != "" {
		q = q.Where("account_id = ?", accountID)
	}
	var rows []ConsentTable
	if err := q.Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("db list consents failed: %w", err)
	}
	return consentsOf(rows), nil
}

// WithdrawConsent is one conditional UPDATE, so two concurrent withdrawals change the row once and
// the first one's time stays.
func (r *postgresRepo) WithdrawConsent(ctx context.Context, id string, now time.Time) (bool, error) {
	var changed bool
	err := r.withAuditUser(ctx, func(tx *gorm.DB) error {
		res := tx.Model(&ConsentTable{}).Where("id = ? AND withdrawn_at IS NULL", id).
			Updates(map[string]any{"withdrawn_at": now.UTC(), "updated_at": now.UTC()})
		changed = res.RowsAffected > 0
		return res.Error
	})
	if err != nil {
		return false, fmt.Errorf("db withdraw consent failed: %w", err)
	}
	return changed, nil
}

// ConsentsFor reads the account's consents for the method with a shared row lock: inside the payment
// lock's transaction a concurrent withdrawal (an UPDATE of the row) waits until the charge ends.
func (r *postgresRepo) ConsentsFor(ctx context.Context, accountID, paymentMethodRef string) ([]domain.Consent, error) {
	var rows []ConsentTable
	err := r.conn(ctx).Clauses(clause.Locking{Strength: "SHARE"}).
		Where("account_id = ? AND payment_method_ref = ?", accountID, paymentMethodRef).Order("given_at, id").Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("db read consents failed: %w", err)
	}
	return consentsOf(rows), nil
}

func consentsOf(rows []ConsentTable) []domain.Consent {
	out := make([]domain.Consent, len(rows))
	for i, row := range rows {
		out[i] = row.domain()
	}
	return out
}
