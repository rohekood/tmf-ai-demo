package repository

import (
	"context"
	"time"

	"gorm.io/gorm/clause"

	"tmf/services/billing-invoicing/internal/core/domain"
	"tmf/services/billing-invoicing/internal/core/ports"
)

// DunningModel is the bill_dunning row.
type DunningModel struct {
	BillID                string `gorm:"primaryKey;type:uuid"`
	BillingAccountID      string
	State                 string
	OverdueAt             time.Time
	RemindersSent         int
	LastReminderAt        *time.Time
	SuspensionRequestedAt *time.Time
	ResolvedAt            *time.Time
	CreatedAt             time.Time
	UpdatedAt             time.Time
}

// TableName is the table of the model.
func (DunningModel) TableName() string { return "bill_dunning" }

func orZero(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.UTC()
}

func (m DunningModel) toDomain() domain.DunningRecord {
	return domain.DunningRecord{
		BillID: m.BillID, BillingAccountID: m.BillingAccountID, State: m.State, OverdueAt: m.OverdueAt.UTC(),
		RemindersSent: m.RemindersSent, LastReminderAt: orZero(m.LastReminderAt),
		SuspensionRequestedAt: orZero(m.SuspensionRequestedAt), ResolvedAt: orZero(m.ResolvedAt), UpdatedAt: m.UpdatedAt.UTC(),
	}
}

var _ ports.DunningRepository = (*Repo)(nil)

// amountDueSQL is domain.Bill.AmountDue as a column expression of bills b.
const amountDueSQL = "b.gross_minor - b.prepaid_minor - b.paid_minor - b.carried_credit_minor"

// dunningRow is a bill with its dunning record, as the two case queries read them.
type dunningRow struct {
	DunningModel
	Currency  string
	BillDate  time.Time
	AmountDue int64
}

func (d dunningRow) toCase() domain.DunningCase {
	return domain.DunningCase{DunningRecord: d.toDomain(), Currency: d.Currency, BillDate: d.BillDate.UTC(), AmountDue: d.AmountDue}
}

// NewOverdue returns the bills that should have a dunning record and have none (see ports).
func (r *Repo) NewOverdue(ctx context.Context, billedBefore time.Time, limit int) ([]domain.DunningCase, error) {
	var rows []struct {
		ID, BillingAccountID, Currency string
		BillDate                       time.Time
		AmountDue                      int64
	}
	err := GetTx(ctx, r.db).Raw(`SELECT b.id, b.billing_account_id, b.currency, b.bill_date, `+amountDueSQL+` AS amount_due
		FROM bills b
		JOIN bill_collections c ON c.bill_id = b.id
		LEFT JOIN bill_dunning d ON d.bill_id = b.id
		WHERE d.bill_id IS NULL AND b.bill_date <= ? AND `+amountDueSQL+` > 0 AND c.failure_reason <> ?
		ORDER BY b.bill_date, b.id LIMIT ?`, billedBefore.UTC(), domain.CollectPredates, limit).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]domain.DunningCase, len(rows))
	for i, m := range rows {
		out[i] = domain.DunningCase{
			DunningRecord: domain.DunningRecord{BillID: m.ID, BillingAccountID: m.BillingAccountID},
			Currency:      m.Currency, BillDate: m.BillDate.UTC(), AmountDue: m.AmountDue,
		}
	}
	return out, nil
}

// OpenCases returns a page of the overdue records, and of the resolved ones whose bill owes money
// again, by bill id after afterBillID (see ports).
func (r *Repo) OpenCases(ctx context.Context, afterBillID string, limit int) ([]domain.DunningCase, error) {
	var rows []dunningRow
	err := GetTx(ctx, r.db).Raw(`SELECT d.*, b.currency, b.bill_date, `+amountDueSQL+` AS amount_due
		FROM bill_dunning d JOIN bills b ON b.id = d.bill_id
		WHERE d.bill_id > COALESCE(NULLIF(?, '')::uuid, '00000000-0000-0000-0000-000000000000') AND (d.state = 'overdue' OR (d.state = 'resolved' AND `+amountDueSQL+` > 0))
		ORDER BY d.bill_id LIMIT ?`, afterBillID, limit).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]domain.DunningCase, len(rows))
	for i, m := range rows {
		out[i] = m.toCase()
	}
	return out, nil
}

// StartDunning inserts the overdue record, once per bill (the primary key).
func (r *Repo) StartDunning(ctx context.Context, c domain.DunningCase, now time.Time) (bool, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return false, err
	}
	res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&DunningModel{
		BillID: c.BillID, BillingAccountID: c.BillingAccountID, State: domain.DunningOverdue, OverdueAt: c.OverdueAt.UTC(),
		CreatedAt: now.UTC(), UpdatedAt: now.UTC(),
	})
	return res.RowsAffected == 1, res.Error
}

// move applies set to the record of the bill if it is in the state (and any extra condition), and
// reports whether it did.
func (r *Repo) move(ctx context.Context, billID, state string, set map[string]any, now time.Time, extra string, args ...any) (bool, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return false, err
	}
	set["updated_at"] = now.UTC()
	res := tx.Model(&DunningModel{}).Where("bill_id = ? AND state = ? "+extra, append([]any{billID, state}, args...)...).Updates(set)
	return res.RowsAffected == 1, res.Error
}

// Reopen moves a resolved record back to overdue.
func (r *Repo) Reopen(ctx context.Context, billID string, now time.Time) (bool, error) {
	return r.move(ctx, billID, domain.DunningResolved, map[string]any{
		"state": domain.DunningOverdue, "resolved_at": nil, "suspension_requested_at": nil,
	}, now, "")
}

// Resolve moves an overdue record to resolved and counts the account's other overdue bills.
func (r *Repo) Resolve(ctx context.Context, billingAccountID, billID string, now time.Time) (bool, int, error) {
	moved, err := r.move(ctx, billID, domain.DunningOverdue, map[string]any{"state": domain.DunningResolved, "resolved_at": now.UTC()}, now, "")
	if err != nil || !moved {
		return false, 0, err
	}
	var n int64
	err = GetTx(ctx, r.db).Model(&DunningModel{}).Where("billing_account_id = ? AND state = ?", billingAccountID, domain.DunningOverdue).Count(&n).Error
	return err == nil, int(n), err
}

// RecordReminder moves the reminders sent from sent to number.
func (r *Repo) RecordReminder(ctx context.Context, billID string, sent, number int, now time.Time) (bool, error) {
	return r.move(ctx, billID, domain.DunningOverdue, map[string]any{"reminders_sent": number, "last_reminder_at": now.UTC()}, now, "AND reminders_sent = ?", sent)
}

// RequestSuspension stamps the suspension request once.
func (r *Repo) RequestSuspension(ctx context.Context, billID string, now time.Time) (bool, error) {
	return r.move(ctx, billID, domain.DunningOverdue, map[string]any{"suspension_requested_at": now.UTC()}, now, "AND suspension_requested_at IS NULL")
}
