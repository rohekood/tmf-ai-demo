package repository

import (
	"context"
)

// NoOpTransactionManager runs fn without a transaction. It is for use case tests whose
// repositories are mocks: a real repository write under it fails with ErrNoTransaction.
type NoOpTransactionManager struct{}

func (tm *NoOpTransactionManager) Run(ctx context.Context, fn func(ctx context.Context) error) error {
	return fn(ctx)
}
