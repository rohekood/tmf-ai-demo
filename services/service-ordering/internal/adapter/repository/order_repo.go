// Package repository stores the service orders in PostgreSQL through GORM.
package repository

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tmf/pkg/erasure"
	"tmf/services/service-ordering/internal/core/domain"
	"tmf/services/service-ordering/internal/core/ports"
)

// Repo implements ports.Repository.
type Repo struct{ db *gorm.DB }

// NewRepo returns a repository over db.
func NewRepo(db *gorm.DB) *Repo { return &Repo{db: db} }

var _ ports.Repository = (*Repo)(nil)

// CreateOrder inserts the order and its items unless the external id has an order already (the
// unique key on external_id), in which case that order is returned. A concurrent insert of the
// same external id waits for the first transaction, then inserts nothing.
func (r *Repo) CreateOrder(ctx context.Context, o domain.Order) (domain.Order, bool, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return domain.Order{}, false, err
	}
	row := orderModel(o)
	res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
	if res.Error != nil {
		return domain.Order{}, false, res.Error
	}
	if res.RowsAffected == 0 {
		existing, err := r.FindOrder(ctx, domain.OrderRef{ExternalID: o.ExternalID}, false)
		return existing, false, err
	}
	items := make([]OrderItemModel, len(o.Items))
	for i, it := range o.Items {
		items[i] = itemModel(o.ID, i, it)
	}
	if err := tx.Create(&items).Error; err != nil {
		return domain.Order{}, false, err
	}
	return o, true, nil
}

// LockExternalID takes a transaction-scoped advisory lock on the external id, so the create of the
// service order and the cancel of its product order take turns even while the order row does not
// exist yet (there is no row to lock). It waits for a transaction that holds it, and is released
// when the transaction ends.
func (r *Repo) LockExternalID(ctx context.Context, externalID string) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", "service_orders:"+externalID).Error
}

// RecordProductCancel remembers that the product order with the external id was cancelled; a
// repeat changes nothing.
func (r *Repo) RecordProductCancel(ctx context.Context, externalID string, at time.Time) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&ProductCancelModel{ExternalID: externalID, CancelledAt: at.UTC()}).Error
}

// ProductCancelled reports whether the cancel of the product order with the external id was
// recorded.
func (r *Repo) ProductCancelled(ctx context.Context, externalID string) (bool, error) {
	var n int64
	err := GetTx(ctx, r.db).Model(&ProductCancelModel{}).Where("external_id = ?", externalID).Count(&n).Error
	return n > 0, err
}

// FindOrder returns the order named by ref with its items in order. forUpdate locks the order's
// row, so concurrent transitions of it take turns.
func (r *Repo) FindOrder(ctx context.Context, ref domain.OrderRef, forUpdate bool) (domain.Order, error) {
	q := GetTx(ctx, r.db)
	if forUpdate {
		q = q.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	var m OrderModel
	var err error
	if ref.ID != "" {
		err = q.First(&m, "id = ?", ref.ID).Error
	} else {
		err = q.First(&m, "external_id = ?", ref.ExternalID).Error
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.Order{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Order{}, err
	}
	if err := actAsSystemIfAnonymised(ctx, m.CustomerID); err != nil {
		return domain.Order{}, err
	}
	orders, err := r.withItems(ctx, []OrderModel{m})
	if err != nil {
		return domain.Order{}, err
	}
	return orders[0], nil
}

// actAsSystemIfAnonymised attributes the rest of the running transaction to the system user when the
// order belongs to an erased customer (its customer id is a tombstone id): the user of the message
// that moves the order on may be the customer, whose id must not come back into the audit trail
// (PERSONAL_DATA.md 4.8); the outbox rows written on the transaction then carry no user either. Outside
// a transaction (a read) nothing is written, so nothing is attributed.
func actAsSystemIfAnonymised(ctx context.Context, customerID string) error {
	if !erasure.IsTombstoneID(customerID) {
		return nil
	}
	tx, ok := ctx.Value(TxKey).(*gorm.DB)
	if !ok || tx == nil {
		return nil
	}
	return SetAuditUser(tx, SystemUser)
}

// withItems reads the items of the orders in one query.
func (r *Repo) withItems(ctx context.Context, rows []OrderModel) ([]domain.Order, error) {
	ids := make([]string, len(rows))
	for i, m := range rows {
		ids[i] = m.ID
	}
	var itemRows []OrderItemModel
	if err := GetTx(ctx, r.db).Where("service_order_id IN ?", ids).Order("service_order_id, position").Find(&itemRows).Error; err != nil {
		return nil, err
	}
	byOrder := make(map[string][]domain.OrderItem, len(rows))
	for _, ir := range itemRows {
		it, err := ir.toDomain()
		if err != nil {
			return nil, err
		}
		byOrder[ir.ServiceOrderID] = append(byOrder[ir.ServiceOrderID], it)
	}
	out := make([]domain.Order, len(rows))
	for i, m := range rows {
		out[i] = m.toDomain(byOrder[m.ID])
	}
	return out, nil
}

// SaveTransition stores the state change of o: the order's state, reason and dates, and the state
// of every item.
func (r *Repo) SaveTransition(ctx context.Context, o domain.Order) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	res := tx.Model(&OrderModel{}).Where("id = ?", o.ID).Updates(map[string]any{
		"state": o.State, "reason": o.Reason, "cancellation_reason": o.CancellationReason, "updated_at": o.UpdatedAt,
		"started_at": o.StartedAt, "completed_at": o.CompletedAt, "cancelled_at": o.CancelledAt,
	})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return domain.ErrNotFound
	}
	return tx.Model(&OrderItemModel{}).Where("service_order_id = ?", o.ID).Update("state", o.State).Error
}

// ListOrders returns one page of the orders matching the filter, newest first, with the total.
func (r *Repo) ListOrders(ctx context.Context, f domain.OrderFilter) ([]domain.Order, int64, error) {
	q := GetTx(ctx, r.db).Model(&OrderModel{})
	if f.ExternalID != "" {
		q = q.Where("external_id = ?", f.ExternalID)
	}
	if f.OrderID != "" {
		q = q.Where("order_id = ?", f.OrderID)
	}
	if f.State != "" {
		q = q.Where("state = ?", f.State)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []OrderModel
	if err := q.Order("created_at DESC, id").Offset(f.Offset).Limit(f.Limit).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	if len(rows) == 0 {
		return []domain.Order{}, total, nil
	}
	orders, err := r.withItems(ctx, rows)
	return orders, total, err
}

// ListInProgressSince returns the ids of the orders that wait too long, oldest first, without
// locking them: inProgress since before cutoff with a requested resource order, or with an
// activation requested since before cutoff (the activation starts after the allocation, so its
// age is its own).
func (r *Repo) ListInProgressSince(ctx context.Context, cutoff time.Time, limit int) ([]string, error) {
	var ids []string
	err := GetTx(ctx, r.db).Model(&OrderModel{}).
		Where("state = ? AND started_at < ?", domain.StateInProgress, cutoff).
		Where("EXISTS (SELECT 1 FROM resource_requests q WHERE q.service_order_id = service_orders.id AND q.state = ?) "+
			"OR EXISTS (SELECT 1 FROM activation_requests a WHERE a.service_order_id = service_orders.id AND a.state = ? AND a.created_at < ?)",
			domain.RequestRequested, domain.ActivationRequested, cutoff).
		Order("started_at, id").Limit(limit).Pluck("id", &ids).Error
	return ids, err
}

// LockInProgressSince locks the order's row if it is still inProgress since before cutoff. SKIP
// LOCKED makes a row somebody else holds (an answer being applied, another replica's monitor)
// count as not found instead of waiting for it.
func (r *Repo) LockInProgressSince(ctx context.Context, id string, cutoff time.Time) (domain.Order, error) {
	var m OrderModel
	err := GetTx(ctx, r.db).Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
		First(&m, "id = ? AND state = ? AND started_at < ?", id, domain.StateInProgress, cutoff).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.Order{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Order{}, err
	}
	if err := actAsSystemIfAnonymised(ctx, m.CustomerID); err != nil {
		return domain.Order{}, err
	}
	orders, err := r.withItems(ctx, []OrderModel{m})
	if err != nil {
		return domain.Order{}, err
	}
	return orders[0], nil
}
