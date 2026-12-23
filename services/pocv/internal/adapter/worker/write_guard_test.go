package worker

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/pocv/internal/adapter/repository"
)

// GAP-016 follow-up: the relay writes its event rows through repository.WriteTx. processBatch
// always reaches it through RunAs, so the refusal is shown on relayBatch directly: a batch on a
// context without a transaction fails with ErrNoTransaction and publishes nothing. The source
// scan over this package is in the repository package's write_guard_test.go.
func TestRelayBatch_RefusesAContextWithoutATransaction(t *testing.T) {
	db := setupTestDB(t)
	published := 0
	w := NewOutboxWorker(db, &mockPublisher{publish: func(context.Context, string, string, any) error {
		published++
		return nil
	}}, "ex")

	err := w.relayBatch(context.Background(), context.Background())
	require.ErrorIs(t, err, repository.ErrNoTransaction)
	assert.Zero(t, published)
}
