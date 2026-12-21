package postgres

import (
	"context"
	"testing"
	"tmf/services/customer-management/internal/domain"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunInTransaction_AuditContextFailure(t *testing.T) {
	tm := NewTransactionManager(failingDB(t, "raw", ""))
	ctx := context.WithValue(context.Background(), domain.UserContextKey, "user-1")

	called := false
	err := tm.RunInTransaction(ctx, func(context.Context) error {
		called = true
		return nil
	})

	require.ErrorIs(t, err, errInjected)
	assert.False(t, called, "the callback must not run when the audit user cannot be set")
}
