package postgres

import (
	"context"
	"errors"
	"testing"

	"tmf/services/customer-management/internal/domain"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// GAP-017: a RunInTransaction inside a running transaction joins it. A second transaction would
// take another pooled connection (a deadlock risk under the pool limit), could not see the outer
// uncommitted writes and would commit or roll back on its own.
func TestRunInTransactionNestedRunJoinsTheContextTransaction(t *testing.T) {
	db, _ := setupTestDB(t)
	require.NoError(t, db.Exec(`CREATE TABLE tx_join_probe (id text)`).Error)
	t.Cleanup(func() { _ = db.Exec(`DROP TABLE tx_join_probe`).Error })
	tm := NewTransactionManager(db)
	user := func(name string) context.Context {
		return context.WithValue(context.Background(), domain.UserContextKey, name)
	}
	scalar := func(ctx context.Context, q string) string {
		var v string
		require.NoError(t, GetTx(ctx, db).Raw(q).Scan(&v).Error)
		return v
	}
	committed := func() int64 {
		var n int64
		require.NoError(t, db.Raw(`SELECT count(*) FROM tx_join_probe`).Scan(&n).Error)
		return n
	}
	reset := func() { require.NoError(t, db.Exec(`TRUNCATE tx_join_probe`).Error) }

	t.Run("sees the outer uncommitted writes on the same connection and audit user", func(t *testing.T) {
		reset()
		require.NoError(t, tm.RunInTransaction(user("alice"), func(outer context.Context) error {
			require.NoError(t, GetTx(outer, db).Exec(`INSERT INTO tx_join_probe VALUES ('a')`).Error)
			outerPID := scalar(outer, `SELECT pg_backend_pid()`)
			return tm.RunInTransaction(outer, func(inner context.Context) error {
				assert.Equal(t, outerPID, scalar(inner, `SELECT pg_backend_pid()`), "same connection")
				assert.Equal(t, "1", scalar(inner, `SELECT count(*) FROM tx_join_probe`), "sees the outer uncommitted insert")
				assert.Equal(t, "alice", scalar(inner, `SELECT current_setting('app.current_user', true)`))
				return GetTx(inner, db).Exec(`INSERT INTO tx_join_probe VALUES ('b')`).Error
			})
		}))
		assert.EqualValues(t, 2, committed())
	})

	t.Run("an inner error rolls the outer transaction back", func(t *testing.T) {
		reset()
		boom := errors.New("boom")
		err := tm.RunInTransaction(user("alice"), func(outer context.Context) error {
			require.NoError(t, GetTx(outer, db).Exec(`INSERT INTO tx_join_probe VALUES ('a')`).Error)
			return tm.RunInTransaction(outer, func(inner context.Context) error {
				require.NoError(t, GetTx(inner, db).Exec(`INSERT INTO tx_join_probe VALUES ('b')`).Error)
				return boom
			})
		})
		require.ErrorIs(t, err, boom)
		assert.Zero(t, committed())
	})

	t.Run("a failed inner statement aborts the outer even when the caller carries on", func(t *testing.T) {
		reset()
		_ = tm.RunInTransaction(user("alice"), func(outer context.Context) error {
			require.NoError(t, GetTx(outer, db).Exec(`INSERT INTO tx_join_probe VALUES ('a')`).Error)
			_ = tm.RunInTransaction(outer, func(inner context.Context) error {
				return GetTx(inner, db).Exec(`SELECT 1/0`).Error
			})
			return nil
		})
		assert.Zero(t, committed(), "one unit of work: nothing commits after the inner statement failed")
	})

	t.Run("a nil transaction in the context is not joined", func(t *testing.T) {
		reset()
		ctx := context.WithValue(user("alice"), txKey{}, (*gorm.DB)(nil))
		require.NoError(t, tm.RunInTransaction(ctx, func(ctx context.Context) error {
			return GetTx(ctx, db).Exec(`INSERT INTO tx_join_probe VALUES ('a')`).Error
		}))
		assert.EqualValues(t, 1, committed())
	})
}
