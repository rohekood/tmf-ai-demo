package repository_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/writeguard"
	"tmf/services/product-catalog-management/internal/adapter/publisher"
	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/core/domain"
)

// GAP-016 follow-up: every table has the audit trigger and only TransactionManager.Run sets the
// audit user, so a write made on the bare connection is audited as the database login. Two
// guards pin that writes happen under Run: a runtime one (WriteTx refuses a context without a
// transaction, driven below through every write method) and a source scan (no write is issued on
// a handle from GetTx or on the repository's own db, which would bypass WriteTx).

func TestWriteTx_RefusesABareContextAndReturnsTheContextTransaction(t *testing.T) {
	_, err := repository.WriteTx(context.Background())
	assert.ErrorIs(t, err, repository.ErrNoTransaction)

	ctx := txCtx(t, setupTestDB(t))
	tx, err := repository.WriteTx(ctx)
	require.NoError(t, err)
	assert.Same(t, ctx.Value(repository.TxKey), tx)

	var nilTx *struct{}
	_, err = repository.WriteTx(context.WithValue(context.Background(), repository.TxKey, nilTx))
	assert.ErrorIs(t, err, repository.ErrNoTransaction, "a context value of the wrong type is no transaction")
}

// Every repository write and every outbox event, called with a context that has no transaction,
// fails with ErrNoTransaction and leaves no row behind (and so no audit row with the wrong user).
func TestWrites_OutsideRunFailAndWriteNothing(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC()
	pub := publisher.NewOutboxPublisher(db)

	cat := &domain.Catalog{ID: "bare-cat", Name: "x"}
	cg := &domain.Category{ID: "bare-cg", Name: "x"}
	sp := &domain.ProductSpecification{ID: "bare-sp", Name: "x"}
	off := &domain.ProductOffering{ID: "bare-off", Name: "x", LastUpdate: now}
	catRepo, cgRepo := repository.NewCatalogRepo(db), repository.NewCategoryRepo(db)
	spRepo, offRepo := repository.NewProductSpecificationRepo(db), repository.NewProductOfferingRepo(db)

	// Seed one row of each kind under Run so Update and Delete have something to touch.
	require.NoError(t, inTx(db, func(ctx context.Context) error {
		for _, err := range []error{catRepo.Create(ctx, cat), cgRepo.Create(ctx, cg), spRepo.Create(ctx, sp), offRepo.Create(ctx, off)} {
			if err != nil {
				return err
			}
		}
		return nil
	}))
	renamed := "renamed"
	cat.Name, cg.Name, sp.Name, off.Name = renamed, renamed, renamed, renamed

	var outboxBefore int64
	require.NoError(t, db.Table("outbox_events").Count(&outboxBefore).Error)

	writes := map[string]func() error{
		"catalog create":  func() error { return catRepo.Create(ctx, &domain.Catalog{ID: "bare-new", Name: "x"}) },
		"catalog update":  func() error { return catRepo.Update(ctx, cat) },
		"catalog delete":  func() error { return catRepo.Delete(ctx, cat.ID) },
		"category create": func() error { return cgRepo.Create(ctx, &domain.Category{ID: "bare-new", Name: "x"}) },
		"category update": func() error { return cgRepo.Update(ctx, cg) },
		"category delete": func() error { return cgRepo.Delete(ctx, cg.ID) },
		"spec create":     func() error { return spRepo.Create(ctx, &domain.ProductSpecification{ID: "bare-new", Name: "x"}) },
		"spec update":     func() error { return spRepo.Update(ctx, sp) },
		"spec delete":     func() error { return spRepo.Delete(ctx, sp.ID) },
		"offering create": func() error {
			return offRepo.Create(ctx, &domain.ProductOffering{ID: "bare-new", Name: "x", LastUpdate: now})
		},
		"offering update": func() error { return offRepo.Update(ctx, off) },
		"offering delete": func() error { return offRepo.Delete(ctx, off.ID) },
		"outbox event":    func() error { return pub.PublishCatalogDeleted(ctx, domain.CatalogDeletedEvent{ID: "bare-cat"}) },
		"outbox event (2)": func() error {
			return pub.PublishProductOfferingCreated(ctx, domain.ProductOfferingCreatedEvent{ProductOffering: off})
		},
	}
	for name, write := range writes {
		assert.ErrorIs(t, write(), repository.ErrNoTransaction, name)
	}

	var n int64
	for _, table := range []string{"catalogs", "categories", "product_specifications", "product_offerings"} {
		require.NoError(t, db.Table(table).Where("name = ?", renamed).Or("id = ?", "bare-new").Count(&n).Error)
		assert.Zero(t, n, table+": no write may have reached the table")
	}
	require.NoError(t, db.Table("outbox_events").Count(&n).Error)
	assert.Equal(t, outboxBefore, n, "no outbox event may have been stored")
}

// writeGuardConfig is the scan configuration of this service (the rules and their fixtures live in
// pkg/writeguard, shared by every service): its repositories and its outbox publisher take their
// write handle from WriteTx.
var writeGuardConfig = writeguard.Config{
	WriteMethods: []string{"Create", "CreateInBatches", "Save", "Update", "Updates", "UpdateColumn", "UpdateColumns", "Delete", "Exec"},
	BareCalls:    []string{"GetTx"},
	BareFields:   []string{"db"},
	// A helper that returns a handle from GetTx or db would hide a bad write behind its own
	// result (helper(ctx).Create), which the scan cannot follow, so no function may return one.
	FlagBareReturns: true,
	// Run returns the error of db.Transaction, not a handle.
	ResultMethods: []string{"Transaction"},
}

func TestRepositoriesAndPublisherNeverWriteOnTheBareConnection(t *testing.T) {
	found, err := writeguard.ScanDirs(writeGuardConfig, ".", "../publisher")
	require.NoError(t, err)
	assert.Empty(t, found,
		"these files write on a handle from GetTx or on db directly: use WriteTx so the write only happens under TransactionManager.Run")
}

// The scan configuration is what makes the guard bite: this pins that it reports a helper that
// returns a GetTx handle (FlagBareReturns) and a write on a bare handle, so turning either off
// does not leave the guard silently weaker.
func TestWriteGuardConfig_ReportsABareHandleReturnedFromAHelper(t *testing.T) {
	const helper = `package p
func w(ctx context.Context) *gorm.DB { return GetTx(ctx, r.db) }
func f(ctx context.Context) { w(ctx).Create(m) }`
	found, err := writeguard.BareWrites("helper.go", helper, writeGuardConfig)
	require.NoError(t, err)
	assert.Len(t, found, 1, "a helper returning a GetTx handle must be reported")

	const bare = `package p
func f(ctx context.Context) { GetTx(ctx, r.db).Create(m) }`
	found, err = writeguard.BareWrites("bare.go", bare, writeGuardConfig)
	require.NoError(t, err)
	assert.Len(t, found, 1, "a write on a GetTx handle must be reported")
}
