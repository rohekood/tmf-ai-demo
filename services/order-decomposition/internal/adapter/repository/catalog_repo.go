package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"tmf/services/order-decomposition/internal/core/domain"
	"tmf/services/order-decomposition/internal/core/ports"

	"gorm.io/gorm"
)

type catalogStore struct{ repo *postgresRepo }

// NewCatalogStore returns the PostgreSQL replica of the service catalog.
func NewCatalogStore(db *gorm.DB) ports.CatalogStore {
	return &catalogStore{repo: &postgresRepo{db: db}}
}

// upsertSQL stores a specification unless the replica holds a newer one (a later or equal
// last_update is overwritten: a redelivery rewrites the same values) or a delete event at or
// after it. A resync tombstone is only an inference, so it is also revived by a listing whose
// last_update equals the tombstone's stamp (the specification was never gone).
const upsertSQL = `
INSERT INTO catalog_service_specifications
    (id, spec_type, lifecycle_status, last_update, deleted_at, dependencies, offerings, characteristics)
VALUES (?, ?, ?, ?, NULL, ?::jsonb, ?::jsonb, ?::jsonb)
ON CONFLICT (id) DO UPDATE SET
    spec_type = EXCLUDED.spec_type, lifecycle_status = EXCLUDED.lifecycle_status,
    last_update = EXCLUDED.last_update, deleted_at = NULL, tombstone_source = 'event', dependencies = EXCLUDED.dependencies,
    offerings = EXCLUDED.offerings, characteristics = EXCLUDED.characteristics, updated_at = now()
WHERE catalog_service_specifications.last_update <= EXCLUDED.last_update
  AND (catalog_service_specifications.deleted_at IS NULL
       OR catalog_service_specifications.deleted_at < EXCLUDED.last_update
       OR (catalog_service_specifications.tombstone_source = 'resync' AND catalog_service_specifications.deleted_at <= EXCLUDED.last_update))`

// removeSQL records a delete as a tombstone, unless the replica holds a version newer than it.
const removeSQL = `
INSERT INTO catalog_service_specifications (id, spec_type, last_update, deleted_at)
VALUES (?, '', ?, ?)
ON CONFLICT (id) DO UPDATE SET deleted_at = EXCLUDED.deleted_at, last_update = EXCLUDED.last_update,
    tombstone_source = 'event', updated_at = now()
WHERE catalog_service_specifications.last_update <= EXCLUDED.last_update`

// tombstoneAbsentSQL records a resync's inference that a specification is gone. It never touches
// a row that is already a tombstone (an event's delete is authoritative) or holds a newer version.
const tombstoneAbsentSQL = `
INSERT INTO catalog_service_specifications (id, spec_type, last_update, deleted_at, tombstone_source)
VALUES (?, '', ?, ?, 'resync')
ON CONFLICT (id) DO UPDATE SET deleted_at = EXCLUDED.deleted_at, last_update = EXCLUDED.last_update,
    tombstone_source = 'resync', updated_at = now()
WHERE catalog_service_specifications.deleted_at IS NULL
  AND catalog_service_specifications.last_update <= EXCLUDED.last_update`

func jsonList(v []string) string {
	if v == nil {
		return "[]"
	}
	// Marshalling a slice of strings cannot fail.
	b, _ := json.Marshal(v)
	return string(b)
}

func (c *catalogStore) UpsertSpecification(ctx context.Context, spec domain.ServiceSpec) error {
	err := c.repo.withUser(ctx, func(tx *gorm.DB) error {
		return tx.Exec(upsertSQL, spec.ID, spec.Type, spec.LifecycleStatus, spec.LastUpdate,
			jsonList(spec.Dependencies), jsonList(spec.Offerings), jsonList(spec.Characteristics)).Error
	})
	if err != nil {
		return fmt.Errorf("db upsert catalog specification failed: %w", err)
	}
	return nil
}

func (c *catalogStore) RemoveSpecification(ctx context.Context, id string, at time.Time) error {
	err := c.repo.withUser(ctx, func(tx *gorm.DB) error {
		return tx.Exec(removeSQL, id, at, at).Error
	})
	if err != nil {
		return fmt.Errorf("db remove catalog specification failed: %w", err)
	}
	return nil
}

func (c *catalogStore) TombstoneAbsentSpecification(ctx context.Context, id string, at time.Time) error {
	err := c.repo.withUser(ctx, func(tx *gorm.DB) error {
		return tx.Exec(tombstoneAbsentSQL, id, at, at).Error
	})
	if err != nil {
		return fmt.Errorf("db tombstone absent catalog specification failed: %w", err)
	}
	return nil
}

func (c *catalogStore) MarkCatalogLoaded(ctx context.Context, at time.Time) error {
	err := c.repo.withUser(ctx, func(tx *gorm.DB) error {
		return tx.Exec(`INSERT INTO catalog_replica_state (singleton, loaded_at) VALUES (true, ?)
			ON CONFLICT (singleton) DO NOTHING`, at).Error
	})
	if err != nil {
		return fmt.Errorf("db mark catalog loaded failed: %w", err)
	}
	return nil
}

func (c *catalogStore) LoadCatalog(ctx context.Context) (domain.Catalog, error) {
	db := c.repo.db.WithContext(ctx)
	var loaded int64
	if err := db.Table("catalog_replica_state").Count(&loaded).Error; err != nil {
		return domain.Catalog{}, fmt.Errorf("db load catalog state failed: %w", err)
	}
	var rows []CatalogSpecTable
	if err := db.Where("deleted_at IS NULL").Order("id").Find(&rows).Error; err != nil {
		return domain.Catalog{}, fmt.Errorf("db load catalog failed: %w", err)
	}
	specs := make([]domain.ServiceSpec, len(rows))
	for i, r := range rows {
		specs[i] = domain.ServiceSpec{
			ID: r.ID, Type: r.SpecType, LifecycleStatus: r.LifecycleStatus, LastUpdate: r.LastUpdate.UTC(),
			Dependencies: parseList(r.Dependencies), Offerings: parseList(r.Offerings), Characteristics: parseList(r.Characteristics),
		}
	}
	return domain.NewCatalog(loaded > 0, specs), nil
}

// parseList reads a JSON array of strings the repository wrote (the column is NOT NULL jsonb and
// only upsertSQL writes it, from jsonList), so it cannot be malformed.
func parseList(raw string) []string {
	var out []string
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}
