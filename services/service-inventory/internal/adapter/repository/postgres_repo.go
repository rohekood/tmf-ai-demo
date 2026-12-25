// Package repository is the PostgreSQL adapter of ports.Repository.
package repository

import (
	"context"
	"errors"
	"fmt"

	"tmf/pkg/audituser"
	"tmf/services/service-inventory/internal/core/domain"
	"tmf/services/service-inventory/internal/core/ports"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// systemUser is the audit identity of a write that carries no user.
var systemUser = audituser.SystemUser("service-inventory")

type postgresRepo struct{ db *gorm.DB }

// NewRepository returns the PostgreSQL repository.
func NewRepository(db *gorm.DB) ports.Repository { return &postgresRepo{db: db} }

func toDomain(row ServiceTable) domain.Service {
	return domain.Service{
		ID: row.ID, ServiceOrderID: row.ServiceOrderID, ServiceOrderItemID: row.ServiceOrderItemID,
		ProductOrderID: row.ProductOrderID, SagaID: row.SagaID, CustomerID: row.CustomerID,
		SpecificationID: row.SpecificationID, State: row.State, CreatedAt: row.CreatedAt.UTC(),
	}
}

// CreateServices inserts the services in one transaction whose first statement sets
// app.current_user, so the audit trigger attributes the writes (docs/architecture/POSTGRES_STANDARDS.md
// s.5). The unique (service_order_id, service_order_item_id) makes a redelivery a no-op.
func (r *postgresRepo) CreateServices(ctx context.Context, services []domain.Service) error {
	if len(services) == 0 {
		return nil
	}
	rows := make([]ServiceTable, len(services))
	for i, s := range services {
		rows[i] = ServiceTable{
			ID: s.ID, ServiceOrderID: s.ServiceOrderID, ServiceOrderItemID: s.ServiceOrderItemID,
			ProductOrderID: s.ProductOrderID, SagaID: s.SagaID, CustomerID: s.CustomerID,
			SpecificationID: s.SpecificationID, State: s.State, CreatedAt: s.CreatedAt, UpdatedAt: s.CreatedAt,
		}
	}
	user := audituser.FromContext(ctx, systemUser)
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", user).Error; err != nil {
			return err
		}
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "service_order_id"}, {Name: "service_order_item_id"}},
			DoNothing: true,
		}).Create(&rows).Error
	})
	if err != nil {
		return fmt.Errorf("db create services failed: %w", err)
	}
	return nil
}

func (r *postgresRepo) GetService(ctx context.Context, id string) (domain.Service, error) {
	var row ServiceTable
	err := r.db.WithContext(ctx).First(&row, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.Service{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Service{}, fmt.Errorf("db get service failed: %w", err)
	}
	return toDomain(row), nil
}

func (r *postgresRepo) ListServices(ctx context.Context, f domain.Filter, offset, limit int) ([]domain.Service, int, error) {
	filtered := r.db.WithContext(ctx).Model(&ServiceTable{})
	if f.CustomerID != "" {
		filtered = filtered.Where("customer_id = ?", f.CustomerID)
	}
	if f.State != "" {
		filtered = filtered.Where("state = ?", f.State)
	}
	// Session makes filtered safe to run twice: Count must not leak its SELECT into the page query.
	filtered = filtered.Session(&gorm.Session{})
	var total int64
	if err := filtered.Count(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("db count services failed: %w", err)
	}
	var rows []ServiceTable
	if err := filtered.Order("created_at DESC, id").Offset(offset).Limit(limit).Find(&rows).Error; err != nil {
		return nil, 0, fmt.Errorf("db list services failed: %w", err)
	}
	services := make([]domain.Service, len(rows))
	for i, row := range rows {
		services[i] = toDomain(row)
	}
	return services, int(total), nil
}
