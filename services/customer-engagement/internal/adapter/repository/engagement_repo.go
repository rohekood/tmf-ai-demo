// Package repository stores messages, loyalty accounts and accruals in PostgreSQL through GORM.
package repository

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tmf/services/customer-engagement/internal/core/domain"
	"tmf/services/customer-engagement/internal/core/ports"
)

// Repo implements ports.Repository.
type Repo struct{ db *gorm.DB }

// NewRepo returns a repository over db.
func NewRepo(db *gorm.DB) *Repo { return &Repo{db: db} }

var _ ports.Repository = (*Repo)(nil)

func notFound(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.ErrNotFound
	}
	return err
}

// CreateMessage inserts the message unless its order already has one of the type (the unique key
// on (order_id, type)), in which case the stored one is returned.
func (r *Repo) CreateMessage(ctx context.Context, m domain.Message) (domain.Message, bool, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return domain.Message{}, false, err
	}
	row := messageModel(m)
	res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
	if res.Error != nil {
		return domain.Message{}, false, res.Error
	}
	if res.RowsAffected == 1 {
		return m, true, nil
	}
	var existing MessageModel
	if err := tx.First(&existing, "order_id = ? AND type = ?", m.OrderID, m.Type).Error; err != nil {
		return domain.Message{}, false, err
	}
	return existing.toDomain(), false, nil
}

// MarkMessageSent moves the message to completed at sentAt.
func (r *Repo) MarkMessageSent(ctx context.Context, id string, sentAt time.Time) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	return tx.Model(&MessageModel{}).Where("id = ?", id).
		Updates(map[string]any{"state": domain.StateCompleted, "send_time": sentAt}).Error
}

// RecordSendFailure adds one to the message's failed sends and moves it to failed when the count
// reaches ceiling, in one statement; it returns the state afterwards.
func (r *Repo) RecordSendFailure(ctx context.Context, id string, ceiling int) (string, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return "", err
	}
	var m MessageModel
	res := tx.Model(&m).Clauses(clause.Returning{Columns: []clause.Column{{Name: "state"}}}).
		Where("id = ? AND state = ?", id, domain.StateInitial).
		Updates(map[string]any{
			"attempts": gorm.Expr("attempts + 1"),
			"state":    gorm.Expr("CASE WHEN attempts + 1 >= ? THEN ? ELSE state END", ceiling, domain.StateFailed),
		})
	if res.Error != nil {
		return "", res.Error
	}
	if res.RowsAffected == 0 {
		return "", domain.ErrNotFound
	}
	return m.State, nil
}

// OrderCustomer returns the customer of any message stored for the order, "" when there is none.
func (r *Repo) OrderCustomer(ctx context.Context, orderID string) (string, error) {
	var ids []string
	if err := GetTx(ctx, r.db).Model(&MessageModel{}).Where("order_id = ?", orderID).
		Order("created_at").Limit(1).Pluck("customer_id", &ids).Error; err != nil {
		return "", err
	}
	if len(ids) == 0 {
		return "", nil
	}
	return ids[0], nil
}

// GetMessage returns one message or domain.ErrNotFound.
func (r *Repo) GetMessage(ctx context.Context, id string) (domain.Message, error) {
	var m MessageModel
	if err := GetTx(ctx, r.db).First(&m, "id = ?", id).Error; err != nil {
		return domain.Message{}, notFound(err)
	}
	return m.toDomain(), nil
}

// ListMessages returns a page of the customer's messages, newest first, and their total.
func (r *Repo) ListMessages(ctx context.Context, customerID string, offset, limit int) ([]domain.Message, int64, error) {
	q := GetTx(ctx, r.db).Model(&MessageModel{}).Where("customer_id = ?", customerID)
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []MessageModel
	if err := q.Order("created_at DESC, id").Offset(offset).Limit(limit).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	out := make([]domain.Message, len(rows))
	for i, m := range rows {
		out[i] = m.toDomain()
	}
	return out, total, nil
}

// Accrue records the accrual and credits the customer's account (created with accountID on the
// first one). The unique key on the order is the idempotency: a second accrual of an order inserts
// nothing, credits nothing and reports false.
func (r *Repo) Accrue(ctx context.Context, a domain.Accrual, accountID string) (bool, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return false, err
	}
	row := AccrualModel{
		ID: a.ID, CustomerID: a.CustomerID, OrderID: a.OrderID, Points: a.Points, Basis: a.Basis,
		Currency: a.Currency, CreatedAt: a.CreatedAt,
	}
	res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
	if res.Error != nil {
		return false, res.Error
	}
	if res.RowsAffected == 0 {
		return false, nil
	}
	account := AccountModel{ID: accountID, CustomerID: a.CustomerID, Balance: a.Points, CreatedAt: a.CreatedAt, UpdatedAt: a.CreatedAt}
	err = tx.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "customer_id"}},
		DoUpdates: clause.Assignments(map[string]any{
			"balance":    gorm.Expr("loyalty_accounts.balance + ?", a.Points),
			"updated_at": a.CreatedAt,
		}),
	}).Create(&account).Error
	return err == nil, err
}

// GetAccount returns one account or domain.ErrNotFound.
func (r *Repo) GetAccount(ctx context.Context, id string) (domain.LoyaltyAccount, error) {
	var m AccountModel
	if err := GetTx(ctx, r.db).First(&m, "id = ?", id).Error; err != nil {
		return domain.LoyaltyAccount{}, notFound(err)
	}
	return m.toDomain(), nil
}

// ListAccounts returns the customer's account, none before their first accrual.
func (r *Repo) ListAccounts(ctx context.Context, customerID string) ([]domain.LoyaltyAccount, error) {
	var rows []AccountModel
	if err := GetTx(ctx, r.db).Where("customer_id = ?", customerID).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]domain.LoyaltyAccount, len(rows))
	for i, m := range rows {
		out[i] = m.toDomain()
	}
	return out, nil
}
