// Package repository is the PostgreSQL adapter of ports.Repository.
package repository

import (
	"context"
	"errors"
	"fmt"

	"tmf/pkg/audituser"
	"tmf/services/product-inventory/internal/core/domain"
	"tmf/services/product-inventory/internal/core/ports"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// systemUser is the audit identity of a write that carries no user.
var systemUser = audituser.SystemUser("product-inventory")

type postgresRepo struct{ db *gorm.DB }

// NewRepository returns the PostgreSQL repository.
func NewRepository(db *gorm.DB) ports.Repository { return &postgresRepo{db: db} }

func toDomain(row ProductTable) domain.Product {
	return domain.Product{
		ID: row.ID, OrderID: row.OrderID, OrderItemID: row.OrderItemID, SagaID: row.SagaID,
		CustomerID: row.CustomerID, OfferingID: row.OfferingID, Quantity: row.Quantity,
		Status: row.Status, CreatedAt: row.CreatedAt.UTC(),
	}
}

// CreateProducts inserts the products in one transaction whose first statement sets
// app.current_user, so the audit trigger attributes the writes (docs/architecture/POSTGRES_STANDARDS.md
// s.5). The unique (order_id, order_item_id) makes a redelivery a no-op.
func (r *postgresRepo) CreateProducts(ctx context.Context, products []domain.Product) error {
	if len(products) == 0 {
		return nil
	}
	rows := make([]ProductTable, len(products))
	for i, p := range products {
		rows[i] = ProductTable{
			ID: p.ID, OrderID: p.OrderID, OrderItemID: p.OrderItemID, SagaID: p.SagaID,
			CustomerID: p.CustomerID, OfferingID: p.OfferingID, Quantity: p.Quantity,
			Status: p.Status, CreatedAt: p.CreatedAt, UpdatedAt: p.CreatedAt,
		}
	}
	user := audituser.FromContext(ctx, systemUser)
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", user).Error; err != nil {
			return err
		}
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "order_id"}, {Name: "order_item_id"}},
			DoNothing: true,
		}).Create(&rows).Error
	})
	if err != nil {
		return fmt.Errorf("db create products failed: %w", err)
	}
	return nil
}

func (r *postgresRepo) GetProduct(ctx context.Context, id string) (domain.Product, error) {
	var row ProductTable
	err := r.db.WithContext(ctx).First(&row, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.Product{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Product{}, fmt.Errorf("db get product failed: %w", err)
	}
	return toDomain(row), nil
}

func (r *postgresRepo) ListProducts(ctx context.Context, customerID string, offset, limit int) ([]domain.Product, int, error) {
	filtered := r.db.WithContext(ctx).Model(&ProductTable{})
	if customerID != "" {
		filtered = filtered.Where("customer_id = ?", customerID)
	}
	// Session makes filtered safe to run twice: Count must not leak its SELECT into the page query.
	filtered = filtered.Session(&gorm.Session{})
	var total int64
	if err := filtered.Count(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("db count products failed: %w", err)
	}
	var rows []ProductTable
	if err := filtered.Order("created_at DESC, id").Offset(offset).Limit(limit).Find(&rows).Error; err != nil {
		return nil, 0, fmt.Errorf("db list products failed: %w", err)
	}
	products := make([]domain.Product, len(rows))
	for i, row := range rows {
		products[i] = toDomain(row)
	}
	return products, int(total), nil
}

// AddPendingOrder upserts the pending order: a repeated failure refreshes the error and
// updated_at (which rotates the order to the back of the sweep) and keeps the first failure's
// created_at (the start of its TTL).
func (r *postgresRepo) AddPendingOrder(ctx context.Context, orderID, sagaID, cause string) error {
	row := PendingOrderTable{OrderID: orderID, SagaID: sagaID, LastError: cause}
	err := r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "order_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"last_error", "updated_at"}),
	}).Create(&row).Error
	if err != nil {
		return fmt.Errorf("db add pending order failed: %w", err)
	}
	return nil
}

func (r *postgresRepo) ListPendingOrders(ctx context.Context, limit int) ([]domain.PendingOrder, error) {
	var rows []PendingOrderTable
	if err := r.db.WithContext(ctx).Order("updated_at, order_id").Limit(limit).Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("db list pending orders failed: %w", err)
	}
	out := make([]domain.PendingOrder, len(rows))
	for i, row := range rows {
		out[i] = domain.PendingOrder{OrderID: row.OrderID, SagaID: row.SagaID, LastError: row.LastError, CreatedAt: row.CreatedAt.UTC()}
	}
	return out, nil
}

func (r *postgresRepo) DeletePendingOrder(ctx context.Context, orderID string) error {
	if err := r.db.WithContext(ctx).Delete(&PendingOrderTable{}, "order_id = ?", orderID).Error; err != nil {
		return fmt.Errorf("db delete pending order failed: %w", err)
	}
	return nil
}
