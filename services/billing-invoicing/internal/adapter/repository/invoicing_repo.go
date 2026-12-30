// Package repository stores the bills in PostgreSQL through GORM.
package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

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
	return tx.Exec("SELECT pg_advisory_xact_lock("+AccountLockHashSQL+")", AccountLockName(billingAccountID)).Error
}

// AccountLockHashSQL is the SQL expression that turns AccountLockName into the advisory lock's
// bigint key; the one place both LockAccount and the tests that watch pg_locks derive it from.
const AccountLockHashSQL = "hashtextextended(?, 0)"

// AccountLockName is the text hashed into the advisory lock key of a billing account.
func AccountLockName(billingAccountID string) string { return "billing-account:" + billingAccountID }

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
		out[i] = domain.Termination{
			OrderID: m.OrderID, ItemKey: m.ItemKey, At: m.TerminatedAt.UTC(), TerminationOrderID: m.TerminationOrderID,
			CreditSettled: m.CreditSettledAt != nil,
		}
	}
	return out, nil
}

// SaveCredits stores the credit notes and marks the terminations settled. A note for a charge that
// already has one is not stored again (the unique charge id), and a termination keeps the time it
// was first settled.
func (r *Repo) SaveCredits(ctx context.Context, billingAccountID string, notes []domain.CreditNote, settled []domain.Termination, now time.Time) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	if len(notes) > 0 {
		rows := make([]CreditNoteModel, len(notes))
		for i, n := range notes {
			rows[i] = creditNoteModel(n)
		}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&rows).Error; err != nil {
			return err
		}
	}
	for _, t := range settled {
		if err := tx.Model(&TerminatedItemModel{}).
			Where("billing_account_id = ? AND order_id = ? AND item_key = ? AND credit_settled_at IS NULL", billingAccountID, t.OrderID, t.ItemKey).
			Update("credit_settled_at", now.UTC()).Error; err != nil {
			return err
		}
	}
	return nil
}

// creditNoteColumns selects a credit note with the bill that invoiced its charge.
const creditNoteColumns = "credit_notes.*, (SELECT l.bill_id FROM bill_lines l WHERE l.charge_id = credit_notes.charge_id) AS original_bill_id"

// UnappliedCredits returns the issued credit notes made before the instant, oldest first.
func (r *Repo) UnappliedCredits(ctx context.Context, billingAccountID string, before time.Time) ([]domain.CreditNote, error) {
	var rows []CreditNoteModel
	if err := GetTx(ctx, r.db).Model(&CreditNoteModel{}).Select(creditNoteColumns).Where("billing_account_id = ? AND state = ? AND issued_at < ?", billingAccountID, domain.CreditIssued, before).
		Order("issued_at, id").Find(&rows).Error; err != nil {
		return nil, err
	}
	return creditNotesOf(rows), nil
}

// OpenCreditBalances returns the bills that ended before the instant, owe the customer money and
// were not taken over by a later bill, oldest first.
func (r *Repo) OpenCreditBalances(ctx context.Context, billingAccountID string, before time.Time) ([]domain.CreditBalance, error) {
	var rows []BillModel
	if err := GetTx(ctx, r.db).Where("billing_account_id = ? AND period_end <= ? AND carried_to_bill_id IS NULL AND gross_minor - prepaid_minor - paid_minor - carried_credit_minor < 0",
		billingAccountID, before).Order("period_start, currency, id").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]domain.CreditBalance, len(rows))
	for i, m := range rows {
		out[i] = domain.CreditBalance{BillID: m.ID, Currency: m.Currency, Amount: m.PrepaidMinor + m.PaidMinor + m.CarriedCreditMinor - m.GrossMinor}
	}
	return out, nil
}

// GetCreditNote returns one credit note or domain.ErrNotFound.
func (r *Repo) GetCreditNote(ctx context.Context, id string) (domain.CreditNote, error) {
	var m CreditNoteModel
	if err := GetTx(ctx, r.db).Model(&CreditNoteModel{}).Select(creditNoteColumns).First(&m, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return domain.CreditNote{}, domain.ErrNotFound
		}
		return domain.CreditNote{}, err
	}
	return m.toDomain(), nil
}

// ListCreditNotes returns a page of the billing account's credit notes, newest first, and their total.
func (r *Repo) ListCreditNotes(ctx context.Context, billingAccountID string, offset, limit int) ([]domain.CreditNote, int64, error) {
	var total int64
	if err := GetTx(ctx, r.db).Model(&CreditNoteModel{}).Where("billing_account_id = ?", billingAccountID).Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []CreditNoteModel
	if err := GetTx(ctx, r.db).Model(&CreditNoteModel{}).Select(creditNoteColumns).Where("billing_account_id = ?", billingAccountID).Order("issued_at DESC, id").
		Offset(offset).Limit(limit).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	return creditNotesOf(rows), total, nil
}

func creditNotesOf(rows []CreditNoteModel) []domain.CreditNote {
	out := make([]domain.CreditNote, len(rows))
	for i, m := range rows {
		out[i] = m.toDomain()
	}
	return out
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
		for _, a := range b.Allocations {
			if err := tx.Create(ptr(allocationModel(a, b.BillingAccountID))).Error; err != nil {
				return err
			}
		}
		for _, from := range b.CarriedFrom {
			res := tx.Model(&BillModel{}).Where("id = ? AND carried_to_bill_id IS NULL", from).Update("carried_to_bill_id", b.ID)
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != 1 {
				return fmt.Errorf("the credit balance of bill %s is already carried: it cannot be carried to bill %s", from, b.ID)
			}
		}
		for _, l := range b.Lines {
			if l.CreditNoteID == "" {
				continue
			}
			res := tx.Model(&CreditNoteModel{}).Where("id = ? AND state = ?", l.CreditNoteID, domain.CreditIssued).
				Updates(map[string]any{"state": domain.CreditApplied, "applied_bill_id": b.ID})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != 1 {
				return fmt.Errorf("credit note %s is not issued: it cannot be applied to bill %s", l.CreditNoteID, b.ID)
			}
		}
	}
	return nil
}

func ptr[T any](v T) *T { return &v }

// RecordOrder stores which checkout saga paid for the order; the first one stands.
func (r *Repo) RecordOrder(ctx context.Context, billingAccountID, orderID, sagaID string) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).
		Create(&OrderSagaModel{OrderID: orderID, BillingAccountID: billingAccountID, SagaID: sagaID}).Error
}

// OrderSagas returns the checkout saga of each of the recorded orders.
func (r *Repo) OrderSagas(ctx context.Context, orderIDs []string) (map[string]string, error) {
	var rows []OrderSagaModel
	if err := GetTx(ctx, r.db).Where("order_id IN ?", orderIDs).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rows))
	for _, m := range rows {
		out[m.OrderID] = m.SagaID
	}
	return out, nil
}

// AllocatedPayments returns the allocations of the payments.
func (r *Repo) AllocatedPayments(ctx context.Context, paymentIDs []string) ([]domain.Allocation, error) {
	var rows []AllocationModel
	if err := GetTx(ctx, r.db).Where("payment_id IN ?", paymentIDs).Order("allocated_at, payment_id, bill_id").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]domain.Allocation, len(rows))
	for i, m := range rows {
		out[i] = m.toDomain()
	}
	return out, nil
}

// AllocateToBill stores the allocation of a later payment and applies it to the bill under the
// bill's row lock: its paid amount grows by the payment and its state follows from what is due. A
// bill whose credit balance was carried on takes nothing: the payment goes to the bill holding the
// credit (see ports.Repository). The unique index on the payment makes it idempotent: an allocation that already exists changes
// nothing and answers false.
func (r *Repo) AllocateToBill(ctx context.Context, a domain.Allocation) (domain.Allocation, bool, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return domain.Allocation{}, false, err
	}
	var b BillModel
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&b, "id = ?", a.BillID).Error; err != nil {
		return domain.Allocation{}, false, err
	}
	// A bill whose credit balance a later bill took over no longer holds that money: the payment
	// follows the credit to the bill that has it now (the carries are one line, never a cycle).
	for b.CarriedToBillID != nil {
		next := *b.CarriedToBillID
		b = BillModel{}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&b, "id = ?", next).Error; err != nil {
			return domain.Allocation{}, false, err
		}
	}
	a.BillID = b.ID
	res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(ptr(allocationModel(a, b.BillingAccountID)))
	if res.Error != nil || res.RowsAffected == 0 {
		return domain.Allocation{}, false, res.Error
	}
	b.PaidMinor += a.Amount
	state := domain.BillState(b.toDomain(nil))
	return a, true, tx.Model(&BillModel{}).Where("id = ?", b.ID).Updates(map[string]any{"paid_minor": b.PaidMinor, "state": state}).Error
}

// ReverseAllocation takes a later payment's allocation off the bill that holds it, under the row
// locks of the bill and of the bills its credit was carried to (always in carry order, the order
// AllocateToBill locks in): the bill's paid amount falls by the payment, and a credit balance the
// bill lost is taken off the bill that carried it, then off the next one, as far as the credit
// went. Each bill's state follows from what is due. The allocation row stays, marked reversed.
// The lookup is scoped to the billing account (defence in depth: the payment ids come from the
// account's own list), so another account's payment id reverses nothing.
func (r *Repo) ReverseAllocation(ctx context.Context, billingAccountID, paymentID, status string, now time.Time) (domain.Allocation, bool, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return domain.Allocation{}, false, err
	}
	var row AllocationModel
	res := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("payment_id = ? AND billing_account_id = ? AND kind = ? AND reversed_at IS NULL", paymentID, billingAccountID, domain.AllocBill).Limit(1).Find(&row)
	if res.Error != nil || res.RowsAffected == 0 {
		return domain.Allocation{}, false, res.Error
	}
	at := now.UTC()
	row.ReversedAt, row.ReversedStatus = &at, &status
	if err := tx.Model(&AllocationModel{}).Where("payment_id = ? AND bill_id = ?", row.PaymentID, row.BillID).
		Updates(map[string]any{"reversed_at": at, "reversed_status": status}).Error; err != nil {
		return domain.Allocation{}, false, err
	}
	billID, shrink := row.BillID, int64(0)
	for first := true; billID != ""; first = false {
		var b BillModel
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&b, "id = ?", billID).Error; err != nil {
			return domain.Allocation{}, false, err
		}
		oldDue := b.toDomain(nil).AmountDue()
		if first {
			b.PaidMinor -= row.AmountMinor
		} else {
			b.CarriedCreditMinor -= shrink
		}
		d := b.toDomain(nil)
		if err := tx.Model(&BillModel{}).Where("id = ?", b.ID).
			Updates(map[string]any{"paid_minor": b.PaidMinor, "carried_credit_minor": b.CarriedCreditMinor, "state": domain.BillState(d)}).Error; err != nil {
			return domain.Allocation{}, false, err
		}
		// The credit this bill lost is what its carrier took over: the next bill loses it too.
		shrink, billID = domain.CreditShrink(oldDue, d.AmountDue()), ""
		if b.CarriedToBillID != nil && shrink > 0 {
			billID = *b.CarriedToBillID
		}
	}
	return row.toDomain(), true, nil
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
	var carried []BillModel
	if err := GetTx(ctx, r.db).Select("id, carried_to_bill_id").Where("carried_to_bill_id IN ?", ids).Order("period_start, currency, id").Find(&carried).Error; err != nil {
		return nil, err
	}
	from := map[string][]string{}
	for _, c := range carried {
		from[*c.CarriedToBillID] = append(from[*c.CarriedToBillID], c.ID)
	}
	var allocs []AllocationModel
	if err := GetTx(ctx, r.db).Where("bill_id IN ? AND reversed_at IS NULL", ids).Order("allocated_at, order_id, payment_id").Find(&allocs).Error; err != nil {
		return nil, err
	}
	paid := map[string][]AllocationModel{}
	for _, a := range allocs {
		paid[a.BillID] = append(paid[a.BillID], a)
	}
	out := make([]domain.Bill, len(rows))
	for i, m := range rows {
		out[i] = m.toDomain(byBill[m.ID])
		out[i].CarriedFrom = from[m.ID]
		for _, a := range paid[m.ID] {
			d := a.toDomain()
			d.Currency = m.Currency
			out[i].Allocations = append(out[i].Allocations, d)
		}
	}
	return out, nil
}
