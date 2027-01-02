package repository

import (
	"context"
	"time"

	"gorm.io/gorm/clause"

	"tmf/services/billing-invoicing/internal/core/ports"
)

// CycleRunModel is the bill_cycle_runs row.
type CycleRunModel struct {
	BillingAccountID string `gorm:"primaryKey"`
	Period           string `gorm:"primaryKey"`
	State            string
	Bills            int
	RanAt            time.Time
}

// TableName is the table of the model.
func (CycleRunModel) TableName() string { return "bill_cycle_runs" }

var _ ports.CycleRepository = (*Repo)(nil)

// CycleAccounts returns the billing accounts this service knows that have no cycle run for the
// period (see ports). An account is known once an order completed for it (order_sagas), a product
// of it ended (terminated_items) or it has a bill: every charge Rating rates for an account
// comes from an order, and the order's completion is what this service records.
func (r *Repo) CycleAccounts(ctx context.Context, period, after string, limit int) ([]string, error) {
	var ids []string
	err := GetTx(ctx, r.db).Raw(`SELECT a.id FROM (
			SELECT billing_account_id AS id FROM order_sagas
			UNION SELECT billing_account_id FROM terminated_items
			UNION SELECT billing_account_id FROM bills
		) a
		WHERE a.id > ? AND NOT EXISTS (
			SELECT 1 FROM bill_cycle_runs c WHERE c.billing_account_id = a.id AND c.period = ?)
		ORDER BY a.id LIMIT ?`, after, period, limit).Scan(&ids).Error
	return ids, err
}

// RecordCycleRun stores that the account's bill run for the period was made; the first record stands.
func (r *Repo) RecordCycleRun(ctx context.Context, billingAccountID, period, state string, bills int, at time.Time) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).
		Create(&CycleRunModel{BillingAccountID: billingAccountID, Period: period, State: state, Bills: bills, RanAt: at}).Error
}
