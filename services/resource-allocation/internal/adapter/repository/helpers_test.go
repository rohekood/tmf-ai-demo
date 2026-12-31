package repository_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/resource-allocation/internal/adapter/repository"
	"tmf/services/resource-allocation/internal/core/domain"
)

var t0 = time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)

// order returns a new order of the external id with one item per specification.
func order(external string, specs ...string) domain.Order {
	req := domain.OrderRequest{ExternalID: external}
	for _, s := range specs {
		req.Items = append(req.Items, domain.ItemRequest{SpecificationID: s})
	}
	return domain.NewOrder(req, t0)
}

// mustAllocate stores the order and allocates every item, in one transaction, as the use case does.
func mustAllocate(t *testing.T, db *gorm.DB, repo *repository.Repo, o domain.Order) domain.Order {
	t.Helper()
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		if _, _, err := repo.CreateOrder(ctx, o); err != nil {
			return err
		}
		for i, it := range o.Items {
			a, err := repo.Allocate(ctx, it.UID, it.SpecificationID, t0)
			if err != nil {
				return err
			}
			if err := repo.SaveAllocation(ctx, it.UID, a); err != nil {
				return err
			}
			o.Items[i].Resource = &a
		}
		return nil
	}))
	return o
}

// mustRelease stores the release of the items (domain.Order.Release) and frees their resources, in one transaction, as the use
// case does through the inventory.
func mustRelease(t *testing.T, db *gorm.DB, repo *repository.Repo, o domain.Order, released []domain.OrderItem) {
	t.Helper()
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		uids := make([]string, len(released))
		for i, it := range released {
			uids[i] = it.UID
		}
		if err := repo.ReleaseResources(ctx, uids); err != nil {
			return err
		}
		return repo.StoreRelease(ctx, o, released)
	}))
}

// failOn makes every statement of the kind on the table fail with the returned error. A raw
// statement (kind "raw", read through Scan) fails when its SQL contains the table argument.
func failOn(db *gorm.DB, kind, table string) error {
	boom := errors.New("injected " + kind + " failure on " + table)
	fail := func(tx *gorm.DB) {
		if tx.Statement.Table == table {
			_ = tx.AddError(boom)
		}
	}
	name := "fail:" + kind + ":" + table
	switch kind {
	case "query", "count":
		_ = db.Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
			if _, isCount := tx.Statement.Dest.(*int64); isCount == (kind == "count") {
				fail(tx)
			}
		})
	case "create":
		_ = db.Callback().Create().Before("gorm:create").Register(name, fail)
	case "update":
		_ = db.Callback().Update().Before("gorm:update").Register(name, fail)
	case "raw":
		_ = db.Callback().Row().Before("gorm:row").Register(name, func(tx *gorm.DB) {
			if strings.Contains(tx.Statement.SQL.String(), table) {
				_ = tx.AddError(boom)
			}
		})
	}
	return boom
}

// failOnSQL makes every raw statement (Scan or Exec) whose SQL matches fail with the returned error.
func failOnSQL(db *gorm.DB, match func(sql string) bool) error {
	boom := errors.New("injected statement failure")
	fail := func(tx *gorm.DB) {
		if match(tx.Statement.SQL.String()) {
			_ = tx.AddError(boom)
		}
	}
	_ = db.Callback().Row().Before("gorm:row").Register("fail:sql:row", fail)
	_ = db.Callback().Raw().Before("gorm:raw").Register("fail:sql:raw", fail)
	return boom
}
