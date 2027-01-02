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
// on (order_id, type)), or its bill (the unique key on (bill_id, type)), in which case the stored
// one is returned.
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
	subject, id := "order_id", m.OrderID
	if m.BillID != "" {
		subject, id = "bill_id", m.BillID
	}
	if err := tx.First(&existing, subject+" = ? AND type = ?", id, m.Type).Error; err != nil {
		return domain.Message{}, false, err
	}
	return existing.toDomain(), false, nil
}

// settleClaimed applies a settle to the message only while its claim is still claimedAt (the
// claim the sender took in ClaimMessage); domain.ErrClaimLost when it is not (a takeover replaced
// or released it) or the message is unknown, and nothing changes.
func settleClaimed(ctx context.Context, id string, claimedAt time.Time, set map[string]any) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	res := tx.Model(&MessageModel{}).Where("id = ? AND claimed_at = ?", id, claimedAt).Updates(set)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return domain.ErrClaimLost
	}
	return nil
}

// MarkMessageSent moves the message to completed at sentAt, while the claim is still claimedAt.
func (r *Repo) MarkMessageSent(ctx context.Context, id string, sentAt, claimedAt time.Time) error {
	return settleClaimed(ctx, id, claimedAt,
		map[string]any{"state": domain.StateCompleted, "send_time": sentAt, "claimed_at": nil})
}

// ClaimMessage marks the message inProgress at at, before the channel is called: the claim is
// committed on its own, so a sender that dies after the send leaves a claim, never an unsent-looking
// message. A completed message is not claimed (domain.ErrNotFound: nothing to claim).
func (r *Repo) ClaimMessage(ctx context.Context, id string, at time.Time) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	res := tx.Model(&MessageModel{}).Where("id = ? AND state <> ?", id, domain.StateCompleted).
		Updates(map[string]any{"state": domain.StateInProgress, "claimed_at": at})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// RecordSendFailure adds one to the message's failed sends and moves it to failed when the count
// reaches ceiling, in one statement, and releases the claim (below the ceiling the message is
// initial again, for the next attempt); it returns the state afterwards. It applies only while the
// claim is still claimedAt, else domain.ErrClaimLost.
func (r *Repo) RecordSendFailure(ctx context.Context, id string, claimedAt time.Time, ceiling int) (string, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return "", err
	}
	var m MessageModel
	res := tx.Model(&m).Clauses(clause.Returning{Columns: []clause.Column{{Name: "state"}}}).
		Where("id = ? AND claimed_at = ? AND state IN ?", id, claimedAt, []string{domain.StateInitial, domain.StateInProgress}).
		Updates(map[string]any{
			"attempts":   gorm.Expr("attempts + 1"),
			"state":      gorm.Expr("CASE WHEN attempts + 1 >= ? THEN ? ELSE ? END", ceiling, domain.StateFailed, domain.StateInitial),
			"claimed_at": nil,
		})
	if res.Error != nil {
		return "", res.Error
	}
	if res.RowsAffected == 0 {
		return "", domain.ErrClaimLost
	}
	return m.State, nil
}

// LockMessageForResend takes the message's row lock until the transaction ends. A row another
// transaction holds is skipped, not waited for, and then told apart from an unknown id by a plain
// read (which a lock does not block): the first is domain.ErrResendInProgress, the second
// domain.ErrNotFound.
func (r *Repo) LockMessageForResend(ctx context.Context, id string) (domain.Message, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return domain.Message{}, err
	}
	var m MessageModel
	err = tx.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate, Options: clause.LockingOptionsSkipLocked}).
		First(&m, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		var held int64
		if err := tx.Model(&MessageModel{}).Where("id = ?", id).Count(&held).Error; err != nil {
			return domain.Message{}, err
		}
		if held == 0 {
			return domain.Message{}, domain.ErrNotFound
		}
		return domain.Message{}, domain.ErrResendInProgress
	}
	if err != nil {
		return domain.Message{}, err
	}
	return m.toDomain(), nil
}

// CompleteResend moves the message to completed at sentAt and resets its failed-send count, while
// the claim is still claimedAt.
func (r *Repo) CompleteResend(ctx context.Context, id string, sentAt, claimedAt time.Time) error {
	return settleClaimed(ctx, id, claimedAt,
		map[string]any{"state": domain.StateCompleted, "send_time": sentAt, "attempts": 0, "claimed_at": nil})
}

// FailResend leaves the message failed, its count reset to the one refusal of the resend, while the
// claim is still claimedAt.
func (r *Repo) FailResend(ctx context.Context, id string, claimedAt time.Time) error {
	return settleClaimed(ctx, id, claimedAt,
		map[string]any{"state": domain.StateFailed, "attempts": 1, "claimed_at": nil})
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
	if a.CustomerType != "" {
		row.CustomerType = &a.CustomerType
	}
	res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
	if res.Error != nil {
		return false, res.Error
	}
	if res.RowsAffected == 0 {
		return false, nil
	}
	lot := TransactionModel{
		ID: a.ID, CustomerID: a.CustomerID, Type: domain.TxAccrual, Points: a.Points, Remaining: a.Points,
		OrderID: &a.OrderID, ExpiresAt: a.ExpiresAt, CreatedAt: a.CreatedAt,
	}
	if err := tx.Create(&lot).Error; err != nil {
		return false, err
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

// lockAccount takes the customer's account row for the rest of the transaction, which serializes
// every change of that customer's points (accrual, reversal, redemption, expiry) and so makes
// each one's reading of the lots and the balance exact. domain.ErrNotFound without an account.
func lockAccount(tx *gorm.DB, customerID string) (AccountModel, error) {
	var a AccountModel
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&a, "customer_id = ?", customerID).Error
	return a, notFound(err)
}

// debit takes points off the account's balance; the table's CHECK (balance >= 0) is the last
// guard behind the callers' own, which only ever take what the lots still hold.
func debit(tx *gorm.DB, accountID string, points int64, at time.Time) error {
	return tx.Model(&AccountModel{}).Where("id = ?", accountID).
		Updates(map[string]any{"balance": gorm.Expr("balance - ?", points), "updated_at": at}).Error
}

// Reverse takes back what of the order's accrued points is still unspent and records it as the
// order's one reversal (id). Points already redeemed or expired are not clawed back, so the
// balance cannot go negative; a second reversal of the order changes nothing.
func (r *Repo) Reverse(ctx context.Context, orderID, id string, at time.Time) (domain.Reversal, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return domain.Reversal{}, err
	}
	var lot TransactionModel
	if err := tx.First(&lot, "order_id = ? AND type = ?", orderID, domain.TxAccrual).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return domain.Reversal{}, nil
		}
		return domain.Reversal{}, err
	}
	account, err := lockAccount(tx, lot.CustomerID)
	if err != nil {
		return domain.Reversal{}, err
	}
	// Re-read under the account lock: a redemption may have spent some of the lot meanwhile.
	if err := tx.First(&lot, "id = ?", lot.ID).Error; err != nil {
		return domain.Reversal{}, err
	}
	row := TransactionModel{ID: id, CustomerID: lot.CustomerID, Type: domain.TxReversal, Points: -lot.Remaining, OrderID: &orderID, CreatedAt: at}
	res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
	if res.Error != nil {
		return domain.Reversal{}, res.Error
	}
	if res.RowsAffected == 0 {
		return domain.Reversal{Found: true}, nil
	}
	if err := tx.Model(&TransactionModel{}).Where("id = ?", lot.ID).Update("remaining", 0).Error; err != nil {
		return domain.Reversal{}, err
	}
	return domain.Reversal{Found: true, Applied: true, Points: lot.Remaining}, debit(tx, account.ID, lot.Remaining, at)
}

// Redeem spends points of the customer, soonest-expiring lot first, skipping lots already past
// their expiry at at. A reference already redeemed changes nothing and reports false. Asking for
// more than the unexpired points left is domain.ErrInsufficientPoints, and nothing changes.
func (r *Repo) Redeem(ctx context.Context, id, customerID string, points int64, reference string, at time.Time) (bool, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return false, err
	}
	account, err := lockAccount(tx, customerID)
	if errors.Is(err, domain.ErrNotFound) {
		return false, domain.ErrInsufficientPoints
	}
	if err != nil {
		return false, err
	}
	row := TransactionModel{ID: id, CustomerID: customerID, Type: domain.TxRedemption, Points: -points, Reference: &reference, CreatedAt: at}
	res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
	if res.Error != nil {
		return false, res.Error
	}
	if res.RowsAffected == 0 {
		return false, nil
	}
	var lots []TransactionModel
	// No row lock of its own: the account lock above already serializes every change of the lots.
	if err := tx.
		Where("customer_id = ? AND type = ? AND remaining > 0 AND (expires_at IS NULL OR expires_at > ?)", customerID, domain.TxAccrual, at).
		Order("expires_at NULLS LAST, created_at, seq").Find(&lots).Error; err != nil {
		return false, err
	}
	need := points
	for _, lot := range lots {
		if need == 0 {
			break
		}
		take := min(need, lot.Remaining)
		if err := tx.Model(&TransactionModel{}).Where("id = ?", lot.ID).Update("remaining", gorm.Expr("remaining - ?", take)).Error; err != nil {
			return false, err
		}
		need -= take
	}
	if need > 0 {
		return false, domain.ErrInsufficientPoints
	}
	return true, debit(tx, account.ID, points, at)
}

// DueLots returns up to limit accruals whose unspent points had expired by at, oldest first,
// without the lots in skip.
func (r *Repo) DueLots(ctx context.Context, at time.Time, limit int, skip []string) ([]domain.Transaction, error) {
	var rows []TransactionModel
	q := GetTx(ctx, r.db).Where("type = ? AND remaining > 0 AND expires_at <= ?", domain.TxAccrual, at)
	if len(skip) > 0 {
		q = q.Where("id NOT IN ?", skip)
	}
	if err := q.Order("expires_at, seq").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]domain.Transaction, len(rows))
	for i, m := range rows {
		out[i] = m.toDomain()
	}
	return out, nil
}

// Expire forfeits the unspent points of the accrual lotID if they expired by at, as the order's
// one expiry (id), and reports how many points it took; 0 when nothing was due (already spent,
// reversed or expired, or not yet due).
func (r *Repo) Expire(ctx context.Context, lotID, id string, at time.Time) (int64, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return 0, err
	}
	var lot TransactionModel
	if err := tx.First(&lot, "id = ? AND type = ?", lotID, domain.TxAccrual).Error; err != nil {
		return 0, notFound(err)
	}
	account, err := lockAccount(tx, lot.CustomerID)
	if err != nil {
		return 0, err
	}
	if err := tx.First(&lot, "id = ?", lotID).Error; err != nil {
		return 0, err
	}
	if lot.Remaining == 0 || lot.ExpiresAt == nil || lot.ExpiresAt.After(at) {
		return 0, nil
	}
	row := TransactionModel{ID: id, CustomerID: lot.CustomerID, Type: domain.TxExpiry, Points: -lot.Remaining, OrderID: lot.OrderID, CreatedAt: at}
	if err := tx.Create(&row).Error; err != nil {
		return 0, err
	}
	if err := tx.Model(&TransactionModel{}).Where("id = ?", lot.ID).Update("remaining", 0).Error; err != nil {
		return 0, err
	}
	return lot.Remaining, debit(tx, account.ID, lot.Remaining, at)
}

// ListTransactions returns a page of the customer's ledger, newest first, and its total.
func (r *Repo) ListTransactions(ctx context.Context, customerID string, offset, limit int) ([]domain.Transaction, int64, error) {
	q := GetTx(ctx, r.db).Model(&TransactionModel{}).Where("customer_id = ?", customerID)
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []TransactionModel
	if err := q.Order("created_at DESC, seq DESC").Offset(offset).Limit(limit).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	out := make([]domain.Transaction, len(rows))
	for i, m := range rows {
		out[i] = m.toDomain()
	}
	return out, total, nil
}

// GetTransaction returns one ledger entry or domain.ErrNotFound.
func (r *Repo) GetTransaction(ctx context.Context, id string) (domain.Transaction, error) {
	var m TransactionModel
	if err := GetTx(ctx, r.db).First(&m, "id = ?", id).Error; err != nil {
		return domain.Transaction{}, notFound(err)
	}
	return m.toDomain(), nil
}

// SaveDeadLetter inserts the dead letter, or refreshes an open one of the same order (an event
// dead-lettered again after a manual re-drive); an accrued one is left alone.
func (r *Repo) SaveDeadLetter(ctx context.Context, d domain.DeadLetter) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	row := DeadLetterModel{
		OrderID: d.OrderID, CustomerID: d.CustomerID, Items: d.Items, Reason: d.Reason, Detail: d.Detail,
		State: domain.DeadLetterOpen, DeadLetteredAt: d.DeadLetteredAt,
	}
	return tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "order_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"customer_id", "items", "reason", "detail", "dead_lettered_at"}),
		Where:     clause.Where{Exprs: []clause.Expression{clause.Eq{Column: clause.Column{Table: "dead_lettered_completions", Name: "state"}, Value: domain.DeadLetterOpen}}},
	}).Create(&row).Error
}

// GetDeadLetter reads the order's dead letter without a lock, or domain.ErrNotFound.
func (r *Repo) GetDeadLetter(ctx context.Context, orderID string) (domain.DeadLetter, error) {
	var m DeadLetterModel
	if err := GetTx(ctx, r.db).First(&m, "order_id = ?", orderID).Error; err != nil {
		return domain.DeadLetter{}, notFound(err)
	}
	return m.toDomain(), nil
}

// LockDeadLetter takes the dead letter's row lock until the transaction ends. A row another
// transaction holds is skipped, not waited for, and then told apart from an unknown order by a
// plain read: the first is domain.ErrReplayInProgress, the second domain.ErrNotFound.
func (r *Repo) LockDeadLetter(ctx context.Context, orderID string) (domain.DeadLetter, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return domain.DeadLetter{}, err
	}
	var m DeadLetterModel
	err = tx.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate, Options: clause.LockingOptionsSkipLocked}).
		First(&m, "order_id = ?", orderID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		var held int64
		if err := tx.Model(&DeadLetterModel{}).Where("order_id = ?", orderID).Count(&held).Error; err != nil {
			return domain.DeadLetter{}, err
		}
		if held == 0 {
			return domain.DeadLetter{}, domain.ErrNotFound
		}
		return domain.DeadLetter{}, domain.ErrReplayInProgress
	}
	if err != nil {
		return domain.DeadLetter{}, err
	}
	return m.toDomain(), nil
}

// SettleDeadLetter counts one replay of the dead letter and stores its outcome.
func (r *Repo) SettleDeadLetter(ctx context.Context, orderID, state, reason, detail string, at time.Time) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	return tx.Model(&DeadLetterModel{}).Where("order_id = ?", orderID).Updates(map[string]any{
		"state": state, "reason": reason, "detail": detail, "replays": gorm.Expr("replays + 1"), "replayed_at": at,
	}).Error
}

// ListDeadLetters returns a page of dead letters, newest first, and their total.
func (r *Repo) ListDeadLetters(ctx context.Context, state, reason string, offset, limit int) ([]domain.DeadLetter, int64, error) {
	q := GetTx(ctx, r.db).Model(&DeadLetterModel{})
	if state != "" {
		q = q.Where("state = ?", state)
	}
	if reason != "" {
		q = q.Where("reason = ?", reason)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []DeadLetterModel
	if err := q.Order("dead_lettered_at DESC, order_id").Offset(offset).Limit(limit).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	out := make([]domain.DeadLetter, len(rows))
	for i, m := range rows {
		out[i] = m.toDomain()
	}
	return out, total, nil
}

// HasAccrual reports whether the order has its accrual.
func (r *Repo) HasAccrual(ctx context.Context, orderID string) (bool, error) {
	var n int64
	err := GetTx(ctx, r.db).Model(&AccrualModel{}).Where("order_id = ?", orderID).Count(&n).Error
	return n > 0, err
}
