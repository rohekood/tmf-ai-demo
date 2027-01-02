package repository

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tmf/services/service-ordering/internal/core/domain"
)

// InstallationModel is the installations row.
type InstallationModel struct {
	OrderID     string `gorm:"primaryKey"`
	WorkOrderID string
	CompletedAt time.Time
	RecordedAt  time.Time
}

// TableName is the table of the model.
func (InstallationModel) TableName() string { return "installations" }

// RecordInstallation stores the installation of a product order unless one is recorded already (the
// first visit stands), and reports whether it was inserted.
func (r *Repo) RecordInstallation(ctx context.Context, i domain.Installation) (bool, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return false, err
	}
	res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&InstallationModel{
		OrderID: i.OrderID, WorkOrderID: i.WorkOrderID, CompletedAt: i.CompletedAt, RecordedAt: i.RecordedAt,
	})
	return res.RowsAffected == 1, res.Error
}

// InstallationRecorded reports whether the installation of the product order was recorded.
func (r *Repo) InstallationRecorded(ctx context.Context, orderID string) (bool, error) {
	var n int64
	err := GetTx(ctx, r.db).Model(&InstallationModel{}).Where("order_id = ?", orderID).Count(&n).Error
	return n > 0, err
}

// LockOrdersOfProduct locks and returns every service order of the product order (its own, and the
// retries of a failed one), in id order, whatever their state. An order stored over REST with no
// orderId is the product order's by its external id.
func (r *Repo) LockOrdersOfProduct(ctx context.Context, productOrderID string) ([]domain.Order, error) {
	var rows []OrderModel
	err := GetTx(ctx, r.db).Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("order_id = ? OR (order_id = '' AND external_id = ?)", productOrderID, productOrderID).
		Order("id").Find(&rows).Error
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	for _, m := range rows {
		if err := actAsSystemIfAnonymised(ctx, m.CustomerID); err != nil {
			return nil, err
		}
	}
	return r.withItems(ctx, rows)
}

// MarkAwaitingInstallation stores when the order started to wait for its installation.
func (r *Repo) MarkAwaitingInstallation(ctx context.Context, serviceOrderID string, at time.Time) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	res := tx.Model(&OrderModel{}).Where("id = ?", serviceOrderID).Update("installation_wait_since", at.UTC())
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// ListAwaitingInstallationSince returns the ids of the inProgress orders that have waited for their
// installation since before cutoff, oldest first, without locking them.
func (r *Repo) ListAwaitingInstallationSince(ctx context.Context, cutoff time.Time, limit int) ([]string, error) {
	var ids []string
	err := GetTx(ctx, r.db).Model(&OrderModel{}).
		Where("state = ? AND installation_wait_since < ?", domain.StateInProgress, cutoff).
		Order("installation_wait_since, id").Limit(limit).Pluck("id", &ids).Error
	return ids, err
}

// LockAwaitingInstallationSince locks the order's row if it still waits for its installation since
// before cutoff; SKIP LOCKED makes a row somebody else holds count as not found.
func (r *Repo) LockAwaitingInstallationSince(ctx context.Context, id string, cutoff time.Time) (domain.Order, error) {
	var m OrderModel
	err := GetTx(ctx, r.db).Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
		First(&m, "id = ? AND state = ? AND installation_wait_since < ?", id, domain.StateInProgress, cutoff).Error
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
