package repository_test

import (
	"context"
	"testing"
	"time"

	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/core/domain"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOfferingRepository_CRUD(t *testing.T) {
	db := setupTestDB(t)
	repo := repository.NewProductOfferingRepo(db)
	specRepo := repository.NewProductSpecificationRepo(db)
	ctx := txCtx(t, db)

	// Need a spec first? GORM AutoMigrate doesn't strictly enforce FK unless defined in tag, but good practice.
	specID := uuid.New().String()
	spec := &domain.ProductSpecification{
		ID:            specID,
		Name:          "Base Spec",
		ProductNumber: "123",
	}
	_ = specRepo.Create(ctx, spec)

	id := uuid.New().String()
	now := time.Now().UTC().Truncate(time.Second)

	offering := &domain.ProductOffering{
		ID:                     id,
		Name:                   "iPhone 13 Offer",
		LifecycleStatus:        "Active",
		ValidFor:               domain.TimePeriod{StartDateTime: &now},
		LastUpdate:             now,
		ProductSpecificationID: &specID,
		ProductOfferingPrice: []domain.ProductOfferingPrice{
			{
				ID:        "price-1",
				PriceType: "recurring",
				Price:     domain.Money{Unit: "USD", Value: 99.99},
				Tax:       []domain.TaxItem{{TaxCategory: "reduced"}},
			},
		},
	}

	// Create
	assert.NoError(t, repo.Create(ctx, offering))

	// Get
	fetched, err := repo.Get(ctx, id)
	assert.NoError(t, err)
	assert.Equal(t, "iPhone 13 Offer", fetched.Name)
	assert.Len(t, fetched.ProductOfferingPrice, 1)
	assert.Equal(t, 99.99, fetched.ProductOfferingPrice[0].Price.Value)
	assert.Equal(t, []domain.TaxItem{{TaxCategory: "reduced"}}, fetched.ProductOfferingPrice[0].Tax)

	// List
	list, err := repo.List(ctx, map[string]any{"name": "iPhone%"})
	assert.NoError(t, err)
	assert.NotEmpty(t, list)

	// Delete
	assert.NoError(t, repo.Delete(ctx, id))
}

func TestOfferingRepository_GetForUpdate(t *testing.T) {
	db := setupTestDB(t)
	repo := repository.NewProductOfferingRepo(db)
	id := uuid.New().String()
	now := time.Now().UTC().Truncate(time.Second)
	ctx := txCtx(t, db)
	require.NoError(t, repo.Create(ctx, &domain.ProductOffering{ID: id, Name: "Locked", LastUpdate: now}))

	t.Run("returns the row", func(t *testing.T) {
		got, err := repo.GetForUpdate(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, "Locked", got.Name)
	})
	t.Run("unknown id is ErrNotFound", func(t *testing.T) {
		_, err := repo.GetForUpdate(ctx, "nope")
		assert.ErrorIs(t, err, domain.ErrNotFound)
	})
	t.Run("without a transaction there is no lock to take", func(t *testing.T) {
		_, err := repo.GetForUpdate(context.Background(), id)
		assert.ErrorIs(t, err, repository.ErrNoTransaction)
	})
	t.Run("a writer of the row waits until the locking transaction ends", func(t *testing.T) {
		require.NoError(t, inTx(db, func(ctx context.Context) error {
			return repo.Create(ctx, &domain.ProductOffering{ID: id + "-w", Name: "W", LastUpdate: now})
		}))
		locked := make(chan struct{})
		release := make(chan struct{})
		holder := make(chan error, 1)
		go func() {
			holder <- inTx(db, func(ctx context.Context) error {
				if _, err := repo.GetForUpdate(ctx, id+"-w"); err != nil {
					return err
				}
				close(locked)
				<-release
				return nil
			})
		}()
		<-locked
		written := make(chan error, 1)
		go func() {
			written <- inTx(db, func(ctx context.Context) error {
				return repo.Update(ctx, &domain.ProductOffering{ID: id + "-w", Name: "W2", LastUpdate: now})
			})
		}()
		select {
		case err := <-written:
			t.Fatalf("the write did not wait for the lock (err=%v)", err)
		case <-time.After(500 * time.Millisecond):
		}
		close(release)
		require.NoError(t, <-holder)
		require.NoError(t, <-written)
	})
}
