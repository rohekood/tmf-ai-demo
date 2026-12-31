// Package repository is the PostgreSQL adapter of ports.Repository.
package repository

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"tmf/pkg/audituser"
	"tmf/services/resource-inventory/internal/core/domain"
	"tmf/services/resource-inventory/internal/core/ports"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// systemUser is the audit identity of a write that carries no user.
var systemUser = audituser.SystemUser("resource-inventory")

type postgresRepo struct{ db *gorm.DB }

// NewRepository returns the PostgreSQL repository.
func NewRepository(db *gorm.DB) ports.Repository { return &postgresRepo{db: db} }

func toDomain(row ResourceTable) domain.Resource {
	r := domain.Resource{
		ID: row.ID, ResourceOrderID: row.ResourceOrderID, ResourceOrderItemID: row.ResourceOrderItemID,
		ExternalID: row.ExternalID, PoolResourceID: row.PoolResourceID, Name: row.Name,
		SpecificationID: row.SpecificationID, State: row.State, CreatedAt: row.CreatedAt.UTC(),
	}
	if row.RetiredAt != nil {
		at := row.RetiredAt.UTC()
		r.RetiredAt = &at
	}
	return r
}

func toRows(resources []domain.Resource) []ResourceTable {
	rows := make([]ResourceTable, len(resources))
	for i, r := range resources {
		rows[i] = ResourceTable{
			ID: r.ID, ResourceOrderID: r.ResourceOrderID, ResourceOrderItemID: r.ResourceOrderItemID,
			ExternalID: r.ExternalID, PoolResourceID: r.PoolResourceID, Name: r.Name,
			SpecificationID: r.SpecificationID, State: r.State, RetiredAt: r.RetiredAt,
			CreatedAt: r.CreatedAt, UpdatedAt: r.CreatedAt,
		}
	}
	return rows
}

// insertIgnoringDuplicates stores rows, skipping those whose (resource order, item) exists. The rows
// go in item id order (all rows share one resource order) whatever the caller's order, so two transactions inserting overlapping
// rows queue on the unique index instead of deadlocking on each other.
func insertIgnoringDuplicates(tx *gorm.DB, rows []ResourceTable) error {
	rows = append([]ResourceTable(nil), rows...)
	sort.Slice(rows, func(i, j int) bool { return rows[i].ResourceOrderItemID < rows[j].ResourceOrderItemID })
	return tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "resource_order_id"}, {Name: "resource_order_item_id"}},
		DoNothing: true,
	}).Create(&rows).Error
}

// inTransaction runs fn in a transaction whose first statement sets app.current_user, so the audit
// trigger attributes the writes (docs/architecture/POSTGRES_STANDARDS.md s.5).
func (r *postgresRepo) inTransaction(ctx context.Context, fn func(tx *gorm.DB) error) error {
	user := audituser.FromContext(ctx, systemUser)
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", user).Error; err != nil {
			return err
		}
		return fn(tx)
	})
}

// lockActivations takes, until the transaction ends, the advisory lock of each distinct external id
// in sorted order (so two transactions locking overlapping sets cannot deadlock). ActivateResources
// (marker insert, then resource update) and CreateResources (resource insert, then update where a
// marker exists) each miss the other's uncommitted insert under READ COMMITTED, leaving resources
// reserved forever; serialising them per external id makes the later one see the earlier's commit.
// The two-key form namespaces the lock so it cannot collide with other users of advisory locks.
func lockActivations(tx *gorm.DB, externalIDs ...string) error {
	ids := append([]string(nil), externalIDs...)
	sort.Strings(ids)
	for i, id := range ids {
		if i > 0 && ids[i-1] == id {
			continue
		}
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtext(?), hashtext(?))", activationLockNamespace, id).Error; err != nil {
			return err
		}
	}
	return nil
}

const activationLockNamespace = "resource-inventory.activation"

// lockOrder takes, until the transaction ends, the advisory lock of a resource order. A completion
// (insert, then retire-nothing) and a cancellation (retire what is visible) of one order each miss
// the other's uncommitted rows under READ COMMITTED; a cancellation without items inserts nothing
// and so has no unique-index conflict to wait on. Both take this lock first, so the later one sees
// the earlier's commit. Lock order is always order, then activations (in sorted order) in both CreateResources and
// ReleaseResources, and ActivateResources takes only activations, so it cannot deadlock.
func lockOrder(tx *gorm.DB, resourceOrderID string) error {
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtext(?), hashtext(?))", orderLockNamespace, resourceOrderID).Error
}

const orderLockNamespace = "resource-inventory.order"

// CreateResources: the unique (resource_order_id, resource_order_item_id) makes a redelivery a no-op.
func (r *postgresRepo) CreateResources(ctx context.Context, resources []domain.Resource) error {
	if len(resources) == 0 {
		return nil
	}
	externalIDs := make([]string, len(resources))
	for i, res := range resources {
		externalIDs[i] = res.ExternalID
	}
	err := r.inTransaction(ctx, func(tx *gorm.DB) error {
		if err := lockOrder(tx, resources[0].ResourceOrderID); err != nil {
			return err
		}
		if err := lockActivations(tx, externalIDs...); err != nil {
			return err
		}
		if err := insertIgnoringDuplicates(tx, toRows(resources)); err != nil {
			return err
		}
		// An activation that arrived before this completion already put its resources in service.
		return moveInService(tx.Where("resource_order_id = ? AND EXISTS (SELECT 1 FROM service_activations a WHERE a.external_id = resources.external_id)",
			resources[0].ResourceOrderID), resources[0].CreatedAt)
	})
	if err != nil {
		return fmt.Errorf("db create resources failed: %w", err)
	}
	return nil
}

// ReleaseResources inserts first, then retires, so a cancellation that overtook its completion
// leaves retired resources that the late completion cannot revive (its insert conflicts).
func (r *postgresRepo) ReleaseResources(ctx context.Context, resourceOrderID string, retired []domain.Resource, at time.Time) error {
	err := r.inTransaction(ctx, func(tx *gorm.DB) error {
		if err := lockOrder(tx, resourceOrderID); err != nil {
			return err
		}
		if len(retired) > 0 {
			if err := insertIgnoringDuplicates(tx, toRows(retired)); err != nil {
				return err
			}
		}
		scope := func() *gorm.DB {
			s := tx.Model(&ResourceTable{}).Where("resource_order_id = ? AND state <> ?", resourceOrderID, domain.StateRetired)
			if len(retired) > 0 {
				itemIDs := make([]string, len(retired))
				for i, r := range retired {
					itemIDs[i] = r.ResourceOrderItemID
				}
				s = s.Where("resource_order_item_id IN ?", itemIDs)
			}
			return s
		}
		// The rows to retire can be updated by an ActivateResources, which holds only the activation
		// lock of its external id. Taking those locks too (after the order lock, sorted) makes the
		// two queue on the advisory lock instead of on each other's row locks, which could deadlock.
		// The order lock keeps the order's rows from changing between this read and the update.
		var externalIDs []string
		if err := scope().Distinct().Pluck("external_id", &externalIDs).Error; err != nil {
			return err
		}
		if err := lockActivations(tx, externalIDs...); err != nil {
			return err
		}
		return scope().
			Updates(map[string]any{"state": domain.StateRetired, "retired_at": at, "updated_at": at}).Error
	})
	if err != nil {
		return fmt.Errorf("db release resources failed: %w", err)
	}
	return nil
}

// moveInService puts the reserved and installed resources the scope selects in service; a retired
// resource is never revived, and one already in service is not touched, so a repeat changes nothing.
func moveInService(scope *gorm.DB, at time.Time) error {
	return scope.Model(&ResourceTable{}).Where("state IN ?", []string{domain.StateReserved, domain.StateInstalled}).
		Updates(map[string]any{"state": domain.StateInService, "updated_at": at}).Error
}

// ActivateResources marks the activation and puts the resources of its service order item (the
// resources whose externalId is the activation's) in service, in one transaction. The marker
// makes the same move happen for resources recorded later by CreateResources.
func (r *postgresRepo) ActivateResources(ctx context.Context, externalID string, at time.Time) error {
	err := r.inTransaction(ctx, func(tx *gorm.DB) error {
		if err := lockActivations(tx, externalID); err != nil {
			return err
		}
		err := tx.Clauses(clause.OnConflict{DoNothing: true}).
			Create(&ActivationTable{ExternalID: externalID, CompletedAt: at, CreatedAt: at}).Error
		if err != nil {
			return err
		}
		return moveInService(tx.Where("external_id = ?", externalID), at)
	})
	if err != nil {
		return fmt.Errorf("db activate resources failed: %w", err)
	}
	return nil
}

func (r *postgresRepo) GetResource(ctx context.Context, id string) (domain.Resource, error) {
	var row ResourceTable
	err := r.db.WithContext(ctx).First(&row, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.Resource{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Resource{}, fmt.Errorf("db get resource failed: %w", err)
	}
	return toDomain(row), nil
}

func (r *postgresRepo) ListResources(ctx context.Context, f domain.Filter, offset, limit int) ([]domain.Resource, int, error) {
	filtered := r.db.WithContext(ctx).Model(&ResourceTable{})
	for column, value := range map[string]string{
		"state": f.State, "specification_id": f.SpecificationID, "name": f.Name, "external_id": f.ExternalID,
	} {
		if value != "" {
			filtered = filtered.Where(column+" = ?", value)
		}
	}
	// Session makes filtered safe to run twice: Count must not leak its SELECT into the page query.
	filtered = filtered.Session(&gorm.Session{})
	var total int64
	if err := filtered.Count(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("db count resources failed: %w", err)
	}
	var rows []ResourceTable
	if err := filtered.Order("created_at DESC, id").Offset(offset).Limit(limit).Find(&rows).Error; err != nil {
		return nil, 0, fmt.Errorf("db list resources failed: %w", err)
	}
	resources := make([]domain.Resource, len(rows))
	for i, row := range rows {
		resources[i] = toDomain(row)
	}
	return resources, int(total), nil
}
