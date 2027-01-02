package repository_test

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/core/domain"
)

// canceledCtx makes every database call fail with a real driver/context error, which is how the
// repositories' "unexpected database error" branches are reached (distinct from not found).
//
// The context carries a transaction begun on a context that is then canceled: writes need a
// transaction (WriteTx) and the canceled one fails every statement with context.Canceled.
func canceledCtx(t *testing.T, db *gorm.DB) context.Context {
	t.Helper()
	live, cancel := context.WithCancel(context.Background())
	tx := db.WithContext(live).Begin()
	require.NoError(t, tx.Error)
	cancel()
	t.Cleanup(func() { _ = tx.Rollback().Error })
	return context.WithValue(context.Background(), repository.TxKey, tx)
}

func TestRepositories_DuplicateCreateReturnsErrAlreadyExists(t *testing.T) {
	db := setupTestDB(t)
	now := time.Now().UTC()

	catRepo := repository.NewCatalogRepo(db)
	cgRepo := repository.NewCategoryRepo(db)
	spRepo := repository.NewProductSpecificationRepo(db)
	offRepo := repository.NewProductOfferingRepo(db)

	cat := &domain.Catalog{ID: "dup-cat", Name: "C"}
	cg := &domain.Category{ID: "dup-cg", Name: "G"}
	sp := &domain.ProductSpecification{ID: "dup-sp", Name: "S", ProductNumber: "1"}
	off := &domain.ProductOffering{ID: "dup-off", Name: "O", LastUpdate: now, ValidFor: domain.TimePeriod{StartDateTime: &now}}

	for name, create := range map[string]func() error{
		"catalog":       func() error { return inTx(db, func(ctx context.Context) error { return catRepo.Create(ctx, cat) }) },
		"category":      func() error { return inTx(db, func(ctx context.Context) error { return cgRepo.Create(ctx, cg) }) },
		"specification": func() error { return inTx(db, func(ctx context.Context) error { return spRepo.Create(ctx, sp) }) },
		"offering":      func() error { return inTx(db, func(ctx context.Context) error { return offRepo.Create(ctx, off) }) },
	} {
		require.NoError(t, create(), name)
		assert.ErrorIs(t, create(), domain.ErrAlreadyExists, name)
	}
}

func TestRepositories_DatabaseErrorsArePropagatedNotMappedToNotFound(t *testing.T) {
	db := setupTestDB(t)
	ctx := canceledCtx(t, db)
	now := time.Now().UTC()

	catRepo := repository.NewCatalogRepo(db)
	cgRepo := repository.NewCategoryRepo(db)
	spRepo := repository.NewProductSpecificationRepo(db)
	offRepo := repository.NewProductOfferingRepo(db)

	ops := map[string]func() error{
		"catalog create":  func() error { return catRepo.Create(ctx, &domain.Catalog{ID: "x", Name: "x"}) },
		"catalog get":     func() error { _, err := catRepo.Get(ctx, "x"); return err },
		"catalog list":    func() error { _, err := catRepo.List(ctx, nil); return err },
		"catalog update":  func() error { return catRepo.Update(ctx, &domain.Catalog{ID: "x", Name: "x"}) },
		"catalog delete":  func() error { return catRepo.Delete(ctx, "x") },
		"category create": func() error { return cgRepo.Create(ctx, &domain.Category{ID: "x", Name: "x"}) },
		"category get":    func() error { _, err := cgRepo.Get(ctx, "x"); return err },
		"category list":   func() error { _, err := cgRepo.List(ctx, nil); return err },
		"category update": func() error { return cgRepo.Update(ctx, &domain.Category{ID: "x", Name: "x"}) },
		"category delete": func() error { return cgRepo.Delete(ctx, "x") },
		"spec create": func() error {
			return spRepo.Create(ctx, &domain.ProductSpecification{ID: "x", Name: "x"})
		},
		"spec get":  func() error { _, err := spRepo.Get(ctx, "x"); return err },
		"spec list": func() error { _, err := spRepo.List(ctx, nil); return err },
		"spec update": func() error {
			return spRepo.Update(ctx, &domain.ProductSpecification{ID: "x", Name: "x"})
		},
		"spec delete": func() error { return spRepo.Delete(ctx, "x") },
		"offering create": func() error {
			return offRepo.Create(ctx, &domain.ProductOffering{ID: "x", Name: "x", LastUpdate: now})
		},
		"offering get":            func() error { _, err := offRepo.Get(ctx, "x"); return err },
		"offering get for update": func() error { _, err := offRepo.GetForUpdate(ctx, "x"); return err },
		"offering list":           func() error { _, err := offRepo.List(ctx, nil); return err },
		"offering update": func() error {
			return offRepo.Update(ctx, &domain.ProductOffering{ID: "x", Name: "x", LastUpdate: now})
		},
		"offering delete": func() error { return offRepo.Delete(ctx, "x") },
	}
	for name, op := range ops {
		err := op()
		require.Error(t, err, name)
		assert.ErrorIs(t, err, context.Canceled, name)
		assert.NotErrorIs(t, err, domain.ErrNotFound, name)
	}
}

func TestListFilters_NarrowResults(t *testing.T) {
	db := setupTestDB(t)
	ctx := txCtx(t, db)
	now := time.Now().UTC()

	catRepo := repository.NewCatalogRepo(db)
	cgRepo := repository.NewCategoryRepo(db)
	spRepo := repository.NewProductSpecificationRepo(db)
	offRepo := repository.NewProductOfferingRepo(db)

	require.NoError(t, catRepo.Create(ctx, &domain.Catalog{ID: "cat-a", Name: "Alpha"}))
	require.NoError(t, catRepo.Create(ctx, &domain.Catalog{ID: "cat-b", Name: "Beta"}))
	catalogs, err := catRepo.List(ctx, map[string]any{"name": "Alpha"})
	require.NoError(t, err)
	require.Len(t, catalogs, 1)
	assert.Equal(t, "cat-a", catalogs[0].ID)

	catA, catB := "cat-a", "cat-b"
	require.NoError(t, cgRepo.Create(ctx, &domain.Category{ID: "cg-1", Name: "One", CatalogID: &catA}))
	require.NoError(t, cgRepo.Create(ctx, &domain.Category{ID: "cg-2", Name: "Two", CatalogID: &catB}))
	cats, err := cgRepo.List(ctx, map[string]any{"catalogId": "cat-b"})
	require.NoError(t, err)
	require.Len(t, cats, 1)
	assert.Equal(t, "cg-2", cats[0].ID)
	cats, err = cgRepo.List(ctx, map[string]any{"name": "One"})
	require.NoError(t, err)
	require.Len(t, cats, 1)
	assert.Equal(t, "cg-1", cats[0].ID)

	require.NoError(t, spRepo.Create(ctx, &domain.ProductSpecification{ID: "sp-1", Name: "Fibre", ProductNumber: "1"}))
	require.NoError(t, spRepo.Create(ctx, &domain.ProductSpecification{ID: "sp-2", Name: "Mobile", ProductNumber: "2"}))
	specs, err := spRepo.List(ctx, map[string]any{"name": "Fibre"})
	require.NoError(t, err)
	require.Len(t, specs, 1)
	assert.Equal(t, "sp-1", specs[0].ID)

	priced := func(id, name, category string, price float64) *domain.ProductOffering {
		return &domain.ProductOffering{
			ID: id, Name: name, LastUpdate: now, ValidFor: domain.TimePeriod{StartDateTime: &now},
			CategoryIDs:          []string{category},
			ProductOfferingPrice: []domain.ProductOfferingPrice{{ID: id + "-p", PriceType: "recurring", Price: domain.Money{Value: price, Unit: "EUR"}}},
		}
	}
	require.NoError(t, offRepo.Create(ctx, priced("off-cheap", "Cheap", "cg-1", 10)))
	require.NoError(t, offRepo.Create(ctx, priced("off-dear", "Dear", "cg-2", 100)))

	ids := func(filters map[string]any) []string {
		offs, err := offRepo.List(ctx, filters)
		require.NoError(t, err)
		var out []string
		for _, o := range offs {
			out = append(out, o.ID)
		}
		return out
	}
	assert.ElementsMatch(t, []string{"off-cheap", "off-dear"}, ids(nil))
	assert.Equal(t, []string{"off-cheap"}, ids(map[string]any{"name": "Cheap"}))
	assert.Equal(t, []string{"off-dear"}, ids(map[string]any{"category": "cg-2"}))
	assert.Equal(t, []string{"off-dear"}, ids(map[string]any{"min_price": 50}))
	assert.Equal(t, []string{"off-cheap"}, ids(map[string]any{"max_price": 50}))
	assert.Equal(t, []string{"off-dear"}, ids(map[string]any{"min_price": 50, "max_price": 500, "category": "cg-2"}))
}

func TestGetTx_FallsBackToDefaultDBWithoutTransaction(t *testing.T) {
	db := setupTestDB(t)

	tx := repository.GetTx(context.Background(), db)

	require.NotNil(t, tx)
	var one int
	require.NoError(t, tx.Raw("SELECT 1").Scan(&one).Error)
	assert.Equal(t, 1, one)
}
