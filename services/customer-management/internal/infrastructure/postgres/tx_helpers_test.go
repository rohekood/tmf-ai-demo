package postgres

import (
	"context"

	"gorm.io/gorm"
)

// asTx makes ctx carry db as its "transaction" so a repository write runs, as the tests of the
// repositories need it to, directly on db (each statement commits by itself, a cancelled ctx or a
// failure-injecting db reaches the repository's error branches). A ctx that already carries a
// transaction is returned unchanged, so it never replaces the one TransactionManager opened.
// Production writes always run under RunInTransaction; the bare-context refusal is pinned by
// write_guard_test.go.
func asTx(ctx context.Context, db *gorm.DB) context.Context {
	if _, ok := ctx.Value(txKey{}).(*gorm.DB); ok {
		return ctx
	}
	return context.WithValue(ctx, txKey{}, db.WithContext(ctx))
}
