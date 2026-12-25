// Package repository stores ServiceSpecifications in PostgreSQL through GORM.
package repository

import (
	"context"
	"errors"
	"fmt"

	"gorm.io/gorm"

	"tmf/services/service-catalog/internal/core/domain"
	"tmf/services/service-catalog/internal/core/ports"
)

// SpecificationRepo implements ports.SpecificationRepository.
type SpecificationRepo struct{ db *gorm.DB }

// NewSpecificationRepo returns a repository over db.
func NewSpecificationRepo(db *gorm.DB) *SpecificationRepo { return &SpecificationRepo{db: db} }

var _ ports.SpecificationRepository = (*SpecificationRepo)(nil)

// Create inserts the specification and its relationships.
func (r *SpecificationRepo) Create(ctx context.Context, spec *domain.ServiceSpecification) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	model := fromDomain(spec)
	if err := tx.Create(&model).Error; err != nil {
		if errors.Is(err, gorm.ErrDuplicatedKey) {
			return domain.ErrAlreadyExists
		}
		return err
	}
	if err := insertRelationships(tx, spec); err != nil {
		return err
	}
	return insertOfferings(tx, spec)
}

// writeLockKey is the fixed key of the advisory lock that serialises writes that read the
// relationship graph (the ASCII of "svcspec").
const writeLockKey int64 = 0x73766373706563

// LockWrites takes the transaction-scoped advisory lock on writeLockKey; it is released at commit
// or rollback. One lock for the whole catalog: it is a small, rarely written table.
func (r *SpecificationRepo) LockWrites(ctx context.Context) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	return tx.Exec("SELECT pg_advisory_xact_lock(?)", writeLockKey).Error
}

// Get returns the specification with its relationships in the order they were written.
func (r *SpecificationRepo) Get(ctx context.Context, id string) (*domain.ServiceSpecification, error) {
	db := GetTx(ctx, r.db)
	var model SpecificationModel
	if err := db.First(&model, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, domain.ErrNotFound
		}
		return nil, err
	}
	var rels []RelationshipModel
	if err := db.Where("source_id = ?", id).Order("position").Find(&rels).Error; err != nil {
		return nil, err
	}
	var offerings []OfferingModel
	if err := db.Where("spec_id = ?", id).Order("position").Find(&offerings).Error; err != nil {
		return nil, err
	}
	return model.toDomain(rels, offerings), nil
}

// List returns one page ordered by name and version, and the number of matches. The relationships
// of the whole page are read with one query.
func (r *SpecificationRepo) List(ctx context.Context, f ports.ListFilter) ([]*domain.ServiceSpecification, int, error) {
	db := GetTx(ctx, r.db)
	query := db.Model(&SpecificationModel{})
	for column, value := range map[string]string{"name": f.Name, "version": f.Version,
		"lifecycle_status": f.LifecycleStatus, "spec_type": f.Type} {
		if value != "" {
			query = query.Where(column+" = ?", value)
		}
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var models []SpecificationModel
	if err := query.Order("name, version, id").Offset(f.Offset).Limit(f.Limit).Find(&models).Error; err != nil {
		return nil, 0, err
	}
	ids := make([]string, len(models))
	for i, m := range models {
		ids[i] = m.ID
	}
	var rels []RelationshipModel
	if err := db.Where("source_id IN ?", ids).Order("source_id, position").Find(&rels).Error; err != nil {
		return nil, 0, err
	}
	var offerings []OfferingModel
	if err := db.Where("spec_id IN ?", ids).Order("spec_id, position").Find(&offerings).Error; err != nil {
		return nil, 0, err
	}
	offeringsBySpec := map[string][]OfferingModel{}
	for _, o := range offerings {
		offeringsBySpec[o.SpecID] = append(offeringsBySpec[o.SpecID], o)
	}
	bySource := map[string][]RelationshipModel{}
	for _, rel := range rels {
		bySource[rel.SourceID] = append(bySource[rel.SourceID], rel)
	}
	specs := make([]*domain.ServiceSpecification, len(models))
	for i, m := range models {
		specs[i] = m.toDomain(bySource[m.ID], offeringsBySpec[m.ID])
	}
	return specs, int(total), nil
}

// Update replaces the writable columns and the whole relationship list of spec.ID.
func (r *SpecificationRepo) Update(ctx context.Context, spec *domain.ServiceSpecification) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	model := fromDomain(spec)
	result := tx.Model(&SpecificationModel{}).Where("id = ?", spec.ID).
		Select("name", "description", "version", "spec_type", "lifecycle_status", "is_bundle",
			"valid_for_start", "valid_for_end", "characteristics", "last_update").
		Updates(&model)
	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrDuplicatedKey) {
			return domain.ErrAlreadyExists
		}
		return result.Error
	}
	if result.RowsAffected == 0 {
		return domain.ErrNotFound
	}
	if err := tx.Delete(&RelationshipModel{}, "source_id = ?", spec.ID).Error; err != nil {
		return err
	}
	if err := insertRelationships(tx, spec); err != nil {
		return err
	}
	if err := tx.Delete(&OfferingModel{}, "spec_id = ?", spec.ID).Error; err != nil {
		return err
	}
	return insertOfferings(tx, spec)
}

// Delete removes the specification and, by cascade, its own relationships. One that another
// specification relates to is refused with domain.ErrInUse.
func (r *SpecificationRepo) Delete(ctx context.Context, id string) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	result := tx.Delete(&SpecificationModel{}, "id = ?", id)
	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrForeignKeyViolated) {
			return domain.ErrInUse
		}
		return result.Error
	}
	if result.RowsAffected == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// insertOfferings links the specification's product offerings; one already linked to another
// specification is refused with domain.ErrOfferingLinked.
func insertOfferings(tx *gorm.DB, spec *domain.ServiceSpecification) error {
	if len(spec.ProductOfferings) == 0 {
		return nil
	}
	offerings := offeringModels(spec)
	if err := tx.Create(&offerings).Error; err != nil {
		if errors.Is(err, gorm.ErrDuplicatedKey) {
			return fmt.Errorf("%w (productOffering of %q)", domain.ErrOfferingLinked, spec.ID)
		}
		return err
	}
	return nil
}

func insertRelationships(tx *gorm.DB, spec *domain.ServiceSpecification) error {
	if len(spec.Relationships) == 0 {
		return nil
	}
	rels := relationshipModels(spec)
	if err := tx.Create(&rels).Error; err != nil {
		if errors.Is(err, gorm.ErrForeignKeyViolated) {
			return &domain.ValidationError{Message: "serviceSpecRelationship: a related specification does not exist"}
		}
		return err
	}
	return nil
}
