package publisher_test

import (
	"context"

	"tmf/services/product-catalog-management/internal/adapter/repository"
)

// inTx runs fn in a committed transaction through the real TransactionManager, keeping the
// values of ctx: the outbox publisher writes only on the context's transaction (WriteTx).
func inTx(ctx context.Context, fn func(ctx context.Context) error) error {
	return repository.NewTransactionManager(sharedDB).Run(ctx, fn)
}
