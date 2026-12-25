package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"tmf/pkg/audituser"
	"tmf/services/product-configurator/internal/core/domain"
	"tmf/services/product-configurator/internal/core/ports"

	"gorm.io/gorm"
)

// systemUser is the audit identity of a write that carries no user.
var systemUser = audituser.SystemUser("product-configurator")

type postgresRepo struct{ db *gorm.DB }

// NewRepository returns the PostgreSQL policy repository.
func NewRepository(db *gorm.DB) ports.PolicyRepository { return &postgresRepo{db: db} }

func toRow(p domain.Policy) PolicyTable {
	rules := make([]ruleJSON, len(p.Rules))
	for i, r := range p.Rules {
		rules[i] = ruleJSON{
			Type: r.Type, Subject: selectorJSON(r.Subject), Target: selectorJSON(r.Target),
			Max: r.Max, Message: r.Message,
		}
	}
	raw, _ := json.Marshal(rules) // a slice of plain strings and ints cannot fail to marshal
	return PolicyTable{
		ID: p.ID, Name: p.Name, Description: p.Description, LifecycleStatus: p.Status, Version: p.Version,
		Rules: string(raw), CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
	}
}

func toDomain(row PolicyTable) (domain.Policy, error) {
	var rules []ruleJSON
	if err := json.Unmarshal([]byte(row.Rules), &rules); err != nil {
		return domain.Policy{}, fmt.Errorf("decode rules of policy %s: %w", row.ID, err)
	}
	p := domain.Policy{
		ID: row.ID, Name: row.Name, Description: row.Description, Status: row.LifecycleStatus,
		Version: row.Version, CreatedAt: row.CreatedAt.UTC(), UpdatedAt: row.UpdatedAt.UTC(),
	}
	for _, r := range rules {
		p.Rules = append(p.Rules, domain.Rule{
			Type: r.Type, Subject: domain.Selector(r.Subject), Target: domain.Selector(r.Target),
			Max: r.Max, Message: r.Message,
		})
	}
	return p, nil
}

func toDomains(rows []PolicyTable) ([]domain.Policy, error) {
	out := make([]domain.Policy, len(rows))
	for i, row := range rows {
		p, err := toDomain(row)
		if err != nil {
			return nil, err
		}
		out[i] = p
	}
	return out, nil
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

func (r *postgresRepo) Create(ctx context.Context, p domain.Policy) error {
	row := toRow(p)
	if err := r.withAuditUser(ctx, func(tx *gorm.DB) error { return tx.Create(&row).Error }); err != nil {
		return fmt.Errorf("db create policy failed: %w", err)
	}
	return nil
}

func (r *postgresRepo) Get(ctx context.Context, id string) (domain.Policy, error) {
	var row PolicyTable
	err := r.db.WithContext(ctx).First(&row, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.Policy{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Policy{}, fmt.Errorf("db get policy failed: %w", err)
	}
	return toDomain(row)
}

func (r *postgresRepo) List(ctx context.Context, status string, offset, limit int) ([]domain.Policy, error) {
	q := r.db.WithContext(ctx).Order("name, id").Offset(offset).Limit(limit)
	if status != "" {
		q = q.Where("lifecycle_status = ?", status)
	}
	var rows []PolicyTable
	if err := q.Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("db list policies failed: %w", err)
	}
	return toDomains(rows)
}

func (r *postgresRepo) ListActive(ctx context.Context) ([]domain.Policy, error) {
	var rows []PolicyTable
	if err := r.db.WithContext(ctx).Where("lifecycle_status = ?", domain.StatusActive).Order("name, id").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("db list active policies failed: %w", err)
	}
	return toDomains(rows)
}

func (r *postgresRepo) Update(ctx context.Context, p domain.Policy) error {
	row := toRow(p)
	var affected int64
	err := r.withAuditUser(ctx, func(tx *gorm.DB) error {
		res := tx.Model(&PolicyTable{}).Where("id = ?", p.ID).Updates(map[string]any{
			"name": row.Name, "description": row.Description, "lifecycle_status": row.LifecycleStatus,
			"version": row.Version, "rules": row.Rules, "updated_at": row.UpdatedAt,
		})
		affected = res.RowsAffected
		return res.Error
	})
	if err != nil {
		return fmt.Errorf("db update policy failed: %w", err)
	}
	if affected == 0 {
		return domain.ErrNotFound
	}
	return nil
}

func (r *postgresRepo) Delete(ctx context.Context, id string) error {
	var affected int64
	err := r.withAuditUser(ctx, func(tx *gorm.DB) error {
		res := tx.Delete(&PolicyTable{}, "id = ?", id)
		affected = res.RowsAffected
		return res.Error
	})
	if err != nil {
		return fmt.Errorf("db delete policy failed: %w", err)
	}
	if affected == 0 {
		return domain.ErrNotFound
	}
	return nil
}
