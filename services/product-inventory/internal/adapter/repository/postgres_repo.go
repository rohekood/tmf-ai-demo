// Package repository is the PostgreSQL adapter of ports.Repository.
package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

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
	p := domain.Product{
		ID: row.ID, OrderID: row.OrderID, OrderItemID: row.OrderItemID, SagaID: row.SagaID,
		CustomerID: row.CustomerID, OfferingID: row.OfferingID, Quantity: row.Quantity,
		Status: row.Status, CreatedAt: row.CreatedAt.UTC(),
	}
	if row.TerminationDate != nil {
		d := row.TerminationDate.UTC()
		p.TerminationDate = &d
	}
	return p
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

// TerminateProducts ends the products in one transaction (audited like the creation). Each row is
// locked, so two deliveries of one event, or two terminations of one product, take turns and the
// first date stands.
func (r *postgresRepo) TerminateProducts(ctx context.Context, customerID string, productIDs []string, at time.Time) error {
	user := audituser.FromContext(ctx, systemUser)
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", user).Error; err != nil {
			return err
		}
		for _, id := range productIDs {
			var row ProductTable
			err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&row, "id = ?", id).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return domain.ErrNotFound
			}
			if err != nil {
				return err
			}
			if row.CustomerID != customerID {
				return fmt.Errorf("%w: product %s is not owned by customer %q", domain.ErrInvalidEvent, id, customerID)
			}
			if row.Status == domain.StatusTerminated {
				continue
			}
			if err := tx.Model(&ProductTable{}).Where("id = ?", id).Updates(map[string]any{
				"status": domain.StatusTerminated, "termination_date": at.UTC(), "updated_at": at.UTC(),
			}).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if errors.Is(err, domain.ErrNotFound) || errors.Is(err, domain.ErrInvalidEvent) {
		return err
	}
	if err != nil {
		return fmt.Errorf("db terminate products failed: %w", err)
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
