// Package repository stores the bills in PostgreSQL through GORM.
package repository

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tmf/services/billing-invoicing/internal/core/domain"
	"tmf/services/billing-invoicing/internal/core/ports"
)

// Repo implements ports.Repository.
type Repo struct{ db *gorm.DB }

// NewRepo returns a repository over db.
func NewRepo(db *gorm.DB) *Repo { return &Repo{db: db} }

var _ ports.Repository = (*Repo)(nil)

// LockAccount takes a transaction-scoped advisory lock on the billing account, so bill runs of one
// account (whatever their periods) run one after the other. It is released at commit or rollback.
func (r *Repo) LockAccount(ctx context.Context, billingAccountID string) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", "billing-account:"+billingAccountID).Error
}

// BillsOfPeriod returns the billing account's bills of the period, by currency.
func (r *Repo) BillsOfPeriod(ctx context.Context, billingAccountID, period string) ([]domain.Bill, error) {
	var rows []BillModel
	if err := GetTx(ctx, r.db).Where("billing_account_id = ? AND period = ?", billingAccountID, period).
		Order("currency").Find(&rows).Error; err != nil {
		return nil, err
	}
	return r.withLines(ctx, rows)
}

// BilledCharges returns the subset of chargeIDs that have a bill line.
func (r *Repo) BilledCharges(ctx context.Context, chargeIDs []string) (map[string]bool, error) {
	var billed []string
	if err := GetTx(ctx, r.db).Model(&LineModel{}).Where("charge_id IN ?", chargeIDs).
		Pluck("charge_id", &billed).Error; err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(billed))
	for _, id := range billed {
		out[id] = true
	}
	return out, nil
}

// RecordTerminations stores the ended order items of the billing account; an item already
// recorded keeps its first date.
func (r *Repo) RecordTerminations(ctx context.Context, billingAccountID string, ended []domain.Termination, terminationOrderID string) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	rows := make([]TerminatedItemModel, len(ended))
	for i, t := range ended {
		rows[i] = TerminatedItemModel{
			BillingAccountID: billingAccountID, OrderID: t.OrderID, ItemKey: t.ItemKey, TerminatedAt: t.At.UTC(),
			TerminationOrderID: terminationOrderID,
		}
	}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&rows).Error
}

// Terminations returns the ended order items of the billing account.
func (r *Repo) Terminations(ctx context.Context, billingAccountID string) ([]domain.Termination, error) {
	var rows []TerminatedItemModel
	if err := GetTx(ctx, r.db).Where("billing_account_id = ?", billingAccountID).Order("order_id, item_key").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]domain.Termination, len(rows))
	for i, m := range rows {
		out[i] = domain.Termination{OrderID: m.OrderID, ItemKey: m.ItemKey, At: m.TerminatedAt.UTC()}
	}
	return out, nil
}

// CreateBills inserts the bills and their lines. The unique keys refuse a second bill of the same
// (account, period, currency) and a second line for a charge: the run is then rolled back whole.
func (r *Repo) CreateBills(ctx context.Context, bills []domain.Bill) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	for _, b := range bills {
		bm := billModel(b)
		if err := tx.Create(&bm).Error; err != nil {
			return err
		}
		if err := tx.Create(lineModels(b, uuid.NewString)).Error; err != nil {
			return err
		}
	}
	return nil
}

// GetBill returns one bill with its lines or domain.ErrNotFound.
func (r *Repo) GetBill(ctx context.Context, id string) (domain.Bill, error) {
	var m BillModel
	if err := GetTx(ctx, r.db).First(&m, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return domain.Bill{}, domain.ErrNotFound
		}
		return domain.Bill{}, err
	}
	bills, err := r.withLines(ctx, []BillModel{m})
	if err != nil {
		return domain.Bill{}, err
	}
	return bills[0], nil
}

// ListBills returns a page of the billing account's bills, newest first, and their total.
func (r *Repo) ListBills(ctx context.Context, billingAccountID string, offset, limit int) ([]domain.Bill, int64, error) {
	q := GetTx(ctx, r.db).Model(&BillModel{}).Where("billing_account_id = ?", billingAccountID)
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []BillModel
	if err := q.Order("bill_date DESC, period DESC, currency").Offset(offset).Limit(limit).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	bills, err := r.withLines(ctx, rows)
	return bills, total, err
}

// withLines loads the lines of the bills (one query) and assembles the domain bills.
func (r *Repo) withLines(ctx context.Context, rows []BillModel) ([]domain.Bill, error) {
	ids := make([]string, len(rows))
	for i, m := range rows {
		ids[i] = m.ID
	}
	var lines []LineModel
	if err := GetTx(ctx, r.db).Where("bill_id IN ?", ids).Order("bill_id, position").Find(&lines).Error; err != nil {
		return nil, err
	}
	byBill := map[string][]domain.Line{}
	for _, l := range lines {
		byBill[l.BillID] = append(byBill[l.BillID], l.toDomain())
	}
	out := make([]domain.Bill, len(rows))
	for i, m := range rows {
		out[i] = m.toDomain(byBill[m.ID])
	}
	return out, nil
}
