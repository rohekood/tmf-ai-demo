// Package repository is the PostgreSQL adapter of ports.Repository.
package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"tmf/pkg/audituser"
	"tmf/services/agreement/internal/core/domain"
	"tmf/services/agreement/internal/core/ports"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// systemUser is the audit identity of a write that carries no user.
var systemUser = audituser.SystemUser("agreement")

type postgresRepo struct{ db *gorm.DB }

// NewRepository returns the PostgreSQL repository.
func NewRepository(db *gorm.DB) ports.Repository { return &postgresRepo{db: db} }

func toRow(a domain.Agreement) AgreementTable {
	// Marshalling slices of plain string structs cannot fail.
	items, _ := json.Marshal(a.Items)
	terms, _ := json.Marshal(a.Terms)
	return AgreementTable{
		ID: a.ID, OrderID: a.OrderID, SagaID: a.SagaID, CustomerID: a.CustomerID, Name: a.Name,
		AgreementType: a.Type, Version: a.Version, Items: string(items), Terms: string(terms),
		ValidFrom: a.ValidFrom, ValidUntil: a.ValidUntil, SignatureState: a.SignatureState,
		SignatureRepresentation: a.SignatureRepresentation, SignedAt: a.SignedAt,
		CreatedAt: a.CreatedAt, UpdatedAt: a.UpdatedAt,
	}
}

func toDomain(row AgreementTable) (domain.Agreement, error) {
	a := domain.Agreement{
		ID: row.ID, OrderID: row.OrderID, SagaID: row.SagaID, CustomerID: row.CustomerID, Name: row.Name,
		Type: row.AgreementType, Version: row.Version, ValidFrom: row.ValidFrom.UTC(), ValidUntil: row.ValidUntil.UTC(),
		SignatureState: row.SignatureState, SignatureRepresentation: row.SignatureRepresentation,
		CreatedAt: row.CreatedAt.UTC(), UpdatedAt: row.UpdatedAt.UTC(),
	}
	if row.SignedAt != nil {
		signed := row.SignedAt.UTC()
		a.SignedAt = &signed
	}
	if err := json.Unmarshal([]byte(row.Items), &a.Items); err != nil {
		return domain.Agreement{}, fmt.Errorf("decode items of agreement %s: %w", row.ID, err)
	}
	if err := json.Unmarshal([]byte(row.Terms), &a.Terms); err != nil {
		return domain.Agreement{}, fmt.Errorf("decode terms of agreement %s: %w", row.ID, err)
	}
	return a, nil
}

// withAuditUser runs fn in a transaction whose first statement sets app.current_user, so the
// audit trigger attributes the writes (docs/architecture/POSTGRES_STANDARDS.md s.5).
func (r *postgresRepo) withAuditUser(ctx context.Context, fn func(tx *gorm.DB) error) error {
	user := audituser.FromContext(ctx, systemUser)
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", user).Error; err != nil {
			return err
		}
		return fn(tx)
	})
}

// CreateAgreement inserts the agreement. The unique order_id makes a redelivery a no-op.
func (r *postgresRepo) CreateAgreement(ctx context.Context, a domain.Agreement) error {
	row := toRow(a)
	err := r.withAuditUser(ctx, func(tx *gorm.DB) error {
		return tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "order_id"}}, DoNothing: true}).Create(&row).Error
	})
	if err != nil {
		return fmt.Errorf("db create agreement failed: %w", err)
	}
	return nil
}

func (r *postgresRepo) GetAgreement(ctx context.Context, id string) (domain.Agreement, error) {
	var row AgreementTable
	err := r.db.WithContext(ctx).First(&row, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.Agreement{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Agreement{}, fmt.Errorf("db get agreement failed: %w", err)
	}
	return toDomain(row)
}

func (r *postgresRepo) ListAgreements(ctx context.Context, f ports.Filter, offset, limit int) ([]domain.Agreement, error) {
	q := r.db.WithContext(ctx).Order("created_at DESC, id").Offset(offset).Limit(limit)
	if f.CustomerID != "" {
		q = q.Where("customer_id = ?", f.CustomerID)
	}
	if f.OrderID != "" {
		q = q.Where("order_id = ?", f.OrderID)
	}
	var rows []AgreementTable
	if err := q.Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("db list agreements failed: %w", err)
	}
	out := make([]domain.Agreement, len(rows))
	for i, row := range rows {
		a, err := toDomain(row)
		if err != nil {
			return nil, err
		}
		out[i] = a
	}
	return out, nil
}

// SaveSignature updates the signature fields only while the stored state is still from, so two
// concurrent answers cannot both win.
func (r *postgresRepo) SaveSignature(ctx context.Context, a domain.Agreement, from string) error {
	var affected int64
	err := r.withAuditUser(ctx, func(tx *gorm.DB) error {
		res := tx.Model(&AgreementTable{}).Where("id = ? AND signature_state = ?", a.ID, from).Updates(map[string]any{
			"signature_state": a.SignatureState, "signature_representation": a.SignatureRepresentation,
			"signed_at": a.SignedAt, "updated_at": a.UpdatedAt,
		})
		affected = res.RowsAffected
		return res.Error
	})
	if err != nil {
		return fmt.Errorf("db save signature failed: %w", err)
	}
	if affected == 0 {
		return domain.ErrInvalidTransition
	}
	return nil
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
