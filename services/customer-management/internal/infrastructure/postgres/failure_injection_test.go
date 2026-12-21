package postgres

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

var errInjected = errors.New("injected failure")

// failingDB returns a gorm handle on the shared test database whose operation op
// ("create", "update", "delete", "query" or "raw"; raw statements have an empty table) fails with errInjected when it targets table.
// The first skip matching statements (optional) succeed. It uses its own connection pool, closed on cleanup, so the shared handle is untouched.
func failingDB(t *testing.T, op, table string, skip ...int) *gorm.DB {
	t.Helper()
	_, connStr := setupTestDB(t)
	db, err := gorm.Open(gormPostgres.Open(connStr), &gorm.Config{})
	require.NoError(t, err)
	t.Cleanup(func() {
		sqlDB, err := db.DB()
		require.NoError(t, err)
		require.NoError(t, sqlDB.Close())
	})

	allowed := 0
	if len(skip) > 0 {
		allowed = skip[0]
	}
	fail := func(db *gorm.DB) {
		if db.Statement.Table != table {
			return
		}
		if allowed > 0 {
			allowed--
			return
		}
		{
			_ = db.AddError(errInjected)
		}
	}
	switch op {
	case "create":
		require.NoError(t, db.Callback().Create().Before("gorm:create").Register("inject:create", fail))
	case "update":
		require.NoError(t, db.Callback().Update().Before("gorm:update").Register("inject:update", fail))
	case "delete":
		require.NoError(t, db.Callback().Delete().Before("gorm:delete").Register("inject:delete", fail))
	case "raw":
		require.NoError(t, db.Callback().Raw().Before("gorm:raw").Register("inject:raw", fail))
	case "query":
		require.NoError(t, db.Callback().Query().Before("gorm:query").Register("inject:query", fail))
	default:
		t.Fatalf("unknown op %q", op)
	}
	return db
}
