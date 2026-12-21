package repository_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/product-catalog-management/internal/adapter/publisher"
	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/core/domain"
	"tmf/services/product-catalog-management/internal/core/ports"
	"tmf/services/product-catalog-management/internal/usecase/catalog"
)

var errRollback = errors.New("forced failure after the repository write")

// failingPublisher saves nothing and fails every catalog event, simulating an
// outbox insert that fails after the entity write.
type failingPublisher struct{ ports.EventPublisher }

func (failingPublisher) PublishCatalogCreated(context.Context, domain.CatalogCreatedEvent) error {
	return errRollback
}
func (failingPublisher) PublishCatalogUpdated(context.Context, domain.CatalogUpdatedEvent) error {
	return errRollback
}
func (failingPublisher) PublishCatalogDeleted(context.Context, domain.CatalogDeletedEvent) error {
	return errRollback
}

func count(t *testing.T, db *gorm.DB, model any, where string, args ...any) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Model(model).Where(where, args...).Count(&n).Error)
	return n
}

func cleanOutbox(t *testing.T, db *gorm.DB) {
	t.Helper()
	require.NoError(t, db.Exec("TRUNCATE TABLE outbox_events").Error)
}

// aggregate bundles the operations under test for one repository.
type aggregate struct {
	name   string
	model  any
	create func(ctx context.Context, db *gorm.DB, id string) error
	update func(ctx context.Context, db *gorm.DB, id string) error
	get    func(ctx context.Context, db *gorm.DB, id string) error
	list   func(ctx context.Context, db *gorm.DB) (int, error)
	delete func(ctx context.Context, db *gorm.DB, id string) error
}

func aggregates() []aggregate {
	now := time.Now().UTC().Truncate(time.Second)
	cat := func(id, name string) *domain.Catalog {
		return &domain.Catalog{ID: id, Name: name, LifecycleStatus: "Active", LastUpdate: now}
	}
	ctg := func(id, name string) *domain.Category {
		return &domain.Category{ID: id, Name: name, IsRoot: true, LifecycleStatus: "Active", LastUpdate: now}
	}
	spec := func(id, name string) *domain.ProductSpecification {
		return &domain.ProductSpecification{ID: id, Name: name, ProductNumber: "P-1", LifecycleStatus: "Active", LastUpdate: now}
	}
	off := func(id, name string) *domain.ProductOffering {
		return &domain.ProductOffering{ID: id, Name: name, LifecycleStatus: "Active", LastUpdate: now}
	}
	return []aggregate{
		{
			name: "catalog", model: &repository.CatalogModel{},
			create: func(ctx context.Context, db *gorm.DB, id string) error {
				return repository.NewCatalogRepo(db).Create(ctx, cat(id, "n"))
			},
			update: func(ctx context.Context, db *gorm.DB, id string) error {
				return repository.NewCatalogRepo(db).Update(ctx, cat(id, "renamed"))
			},
			get: func(ctx context.Context, db *gorm.DB, id string) error {
				_, err := repository.NewCatalogRepo(db).Get(ctx, id)
				return err
			},
			list: func(ctx context.Context, db *gorm.DB) (int, error) {
				r, err := repository.NewCatalogRepo(db).List(ctx, nil)
				return len(r), err
			},
			delete: func(ctx context.Context, db *gorm.DB, id string) error {
				return repository.NewCatalogRepo(db).Delete(ctx, id)
			},
		},
		{
			name: "category", model: &repository.CategoryModel{},
			create: func(ctx context.Context, db *gorm.DB, id string) error {
				return repository.NewCategoryRepo(db).Create(ctx, ctg(id, "n"))
			},
			update: func(ctx context.Context, db *gorm.DB, id string) error {
				return repository.NewCategoryRepo(db).Update(ctx, ctg(id, "renamed"))
			},
			get: func(ctx context.Context, db *gorm.DB, id string) error {
				_, err := repository.NewCategoryRepo(db).Get(ctx, id)
				return err
			},
			list: func(ctx context.Context, db *gorm.DB) (int, error) {
				r, err := repository.NewCategoryRepo(db).List(ctx, nil)
				return len(r), err
			},
			delete: func(ctx context.Context, db *gorm.DB, id string) error {
				return repository.NewCategoryRepo(db).Delete(ctx, id)
			},
		},
		{
			name: "specification", model: &repository.ProductSpecificationModel{},
			create: func(ctx context.Context, db *gorm.DB, id string) error {
				return repository.NewProductSpecificationRepo(db).Create(ctx, spec(id, "n"))
			},
			update: func(ctx context.Context, db *gorm.DB, id string) error {
				return repository.NewProductSpecificationRepo(db).Update(ctx, spec(id, "renamed"))
			},
			get: func(ctx context.Context, db *gorm.DB, id string) error {
				_, err := repository.NewProductSpecificationRepo(db).Get(ctx, id)
				return err
			},
			list: func(ctx context.Context, db *gorm.DB) (int, error) {
				r, err := repository.NewProductSpecificationRepo(db).List(ctx, nil)
				return len(r), err
			},
			delete: func(ctx context.Context, db *gorm.DB, id string) error {
				return repository.NewProductSpecificationRepo(db).Delete(ctx, id)
			},
		},
		{
			name: "offering", model: &repository.ProductOfferingModel{},
			create: func(ctx context.Context, db *gorm.DB, id string) error {
				return repository.NewProductOfferingRepo(db).Create(ctx, off(id, "n"))
			},
			update: func(ctx context.Context, db *gorm.DB, id string) error {
				return repository.NewProductOfferingRepo(db).Update(ctx, off(id, "renamed"))
			},
			get: func(ctx context.Context, db *gorm.DB, id string) error {
				_, err := repository.NewProductOfferingRepo(db).Get(ctx, id)
				return err
			},
			list: func(ctx context.Context, db *gorm.DB) (int, error) {
				r, err := repository.NewProductOfferingRepo(db).List(ctx, nil)
				return len(r), err
			},
			delete: func(ctx context.Context, db *gorm.DB, id string) error {
				return repository.NewProductOfferingRepo(db).Delete(ctx, id)
			},
		},
	}
}

// TestRepositories_WritesRollBackWithTransaction: a failure after the
// repository write inside tm.Run must leave no entity row behind.
func TestRepositories_WritesRollBackWithTransaction(t *testing.T) {
	for _, a := range aggregates() {
		t.Run(a.name, func(t *testing.T) {
			db := setupTestDB(t)
			tm := repository.NewTransactionManager(db)
			ctx := context.Background()

			// Create rolls back.
			id := uuid.New().String()
			err := tm.Run(ctx, func(ctx context.Context) error {
				require.NoError(t, a.create(ctx, db, id))
				return errRollback
			})
			assert.ErrorIs(t, err, errRollback)
			assert.Zero(t, count(t, db, a.model, "id = ?", id), "created row must roll back")

			// Update rolls back.
			require.NoError(t, a.create(ctx, db, id))
			err = tm.Run(ctx, func(ctx context.Context) error {
				require.NoError(t, a.update(ctx, db, id))
				return errRollback
			})
			assert.ErrorIs(t, err, errRollback)
			assert.Equal(t, int64(1), count(t, db, a.model, "id = ? AND name = ?", id, "n"), "update must roll back")

			// Delete rolls back.
			err = tm.Run(ctx, func(ctx context.Context) error {
				require.NoError(t, a.delete(ctx, db, id))
				return errRollback
			})
			assert.ErrorIs(t, err, errRollback)
			assert.Equal(t, int64(1), count(t, db, a.model, "id = ?", id), "delete must roll back")

			// Commit path persists.
			id2 := uuid.New().String()
			require.NoError(t, tm.Run(ctx, func(ctx context.Context) error { return a.create(ctx, db, id2) }))
			assert.Equal(t, int64(1), count(t, db, a.model, "id = ?", id2))
		})
	}
}

// TestRepositories_ReadsSeeTransactionState: reads and writes inside tm.Run
// use the transaction, so they observe the transaction's uncommitted rows.
func TestRepositories_ReadsSeeTransactionState(t *testing.T) {
	for _, a := range aggregates() {
		t.Run(a.name, func(t *testing.T) {
			db := setupTestDB(t)
			tm := repository.NewTransactionManager(db)
			ctx := context.Background()
			id := uuid.New().String()

			err := tm.Run(ctx, func(ctx context.Context) error {
				// Uncommitted write through the repository.
				require.NoError(t, a.create(ctx, db, id))
				// Outside the tx the row must be invisible until commit.
				assert.Zero(t, count(t, db, a.model, "id = ?", id))
				assert.NoError(t, a.get(ctx, db, id))
				n, err := a.list(ctx, db)
				assert.NoError(t, err)
				assert.Equal(t, 1, n)
				assert.NoError(t, a.update(ctx, db, id))
				assert.NoError(t, a.delete(ctx, db, id))
				return errRollback
			})
			assert.ErrorIs(t, err, errRollback)
		})
	}
}

func TestCatalogUseCases_RollbackWhenPublisherFails(t *testing.T) {
	db := setupTestDB(t)
	cleanOutbox(t, db)
	ctx := context.Background()
	tm := repository.NewTransactionManager(db)
	repo := repository.NewCatalogRepo(db)
	failing := failingPublisher{}

	// Create: entity must not persist when the event cannot be written.
	_, err := catalog.NewCreateCatalog(repo, failing, tm).Execute(ctx, ports.CreateCatalogInput{Name: "Atomic"})
	assert.ErrorIs(t, err, errRollback)
	assert.Zero(t, count(t, db, &repository.CatalogModel{}, "name = ?", "Atomic"))

	// Seed through the real use case (entity + outbox row commit together).
	real := publisher.NewOutboxPublisher(db)
	created, err := catalog.NewCreateCatalog(repo, real, tm).Execute(ctx, ports.CreateCatalogInput{Name: "Atomic"})
	require.NoError(t, err)
	assert.Equal(t, int64(1), count(t, db, &repository.CatalogModel{}, "id = ?", created.ID))
	assert.Equal(t, int64(1), count(t, db, &repository.OutboxEventModel{}, "routing_key = ?", "evt.catalog.catalog.created"))

	// Update: change must roll back.
	newName := "Changed"
	_, err = catalog.NewUpdateCatalogUseCase(repo, failing, tm).Execute(ctx, ports.UpdateCatalogInput{ID: created.ID, Name: &newName})
	assert.ErrorIs(t, err, errRollback)
	assert.Equal(t, int64(1), count(t, db, &repository.CatalogModel{}, "id = ? AND name = ?", created.ID, "Atomic"))

	// Delete: row must survive.
	err = catalog.NewDeleteCatalogUseCase(repo, failing, tm).Execute(ctx, ports.DeleteCatalogInput{ID: created.ID})
	assert.ErrorIs(t, err, errRollback)
	assert.Equal(t, int64(1), count(t, db, &repository.CatalogModel{}, "id = ?", created.ID))
}
