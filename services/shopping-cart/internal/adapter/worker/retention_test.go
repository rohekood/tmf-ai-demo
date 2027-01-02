package worker_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/shopping-cart/internal/adapter/worker"
)

type fakeRetentionStore struct {
	mu                    sync.Mutex
	cartCalls, ledgerCall int
	cutoff                time.Time
	batch, maxCarts       int
	ledgerRetention       time.Duration
	carts, items, ledger  int64
	cartErr, ledgerErr    error
	cartPass              chan struct{}
}

func (f *fakeRetentionStore) PruneCarts(_ context.Context, cutoff time.Time, batch, maxCarts int) (int64, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cartCalls++
	f.cutoff, f.batch, f.maxCarts = cutoff, batch, maxCarts
	if f.cartPass != nil {
		select {
		case f.cartPass <- struct{}{}:
		default:
		}
	}
	return f.carts, f.items, f.cartErr
}

func (f *fakeRetentionStore) PruneLedger(_ context.Context, retention time.Duration) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ledgerCall++
	f.ledgerRetention = retention
	return f.ledger, f.ledgerErr
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func TestRetentionJob_PruneUsesTheGraceAndTheBatchAndReportsWhatItDeleted(t *testing.T) {
	buf := captureLog(t)
	store := &fakeRetentionStore{carts: 3, items: 4, ledger: 2}
	before := time.Now()

	worker.NewRetentionJob(store, 48*time.Hour, 2160*time.Hour, 25, 100, time.Hour).Prune(context.Background())

	assert.WithinDuration(t, before.Add(-48*time.Hour), store.cutoff, 5*time.Second)
	assert.Equal(t, 25, store.batch)
	assert.Equal(t, 100, store.maxCarts)
	assert.Equal(t, 2160*time.Hour, store.ledgerRetention)
	assert.Contains(t, buf.String(), "pruned abandoned carts")
	assert.Contains(t, buf.String(), "pruned the erasure ledger")
}

func TestRetentionJob_PruneLeavesTheLedgerAloneWhenNoRetentionIsSet(t *testing.T) {
	buf := captureLog(t)
	store := &fakeRetentionStore{}

	worker.NewRetentionJob(store, time.Hour, 0, 10, 50, time.Hour).Prune(context.Background())

	assert.Equal(t, 1, store.cartCalls)
	assert.Zero(t, store.ledgerCall)
	assert.NotContains(t, buf.String(), "pruned")
}

func TestRetentionJob_PruneLogsAFailureAndStillPrunesTheLedger(t *testing.T) {
	buf := captureLog(t)
	store := &fakeRetentionStore{cartErr: errors.New("carts down"), ledgerErr: errors.New("ledger down")}

	worker.NewRetentionJob(store, time.Hour, time.Hour, 10, 50, time.Hour).Prune(context.Background())

	assert.Equal(t, 1, store.ledgerCall)
	assert.Contains(t, buf.String(), "pruning abandoned carts failed")
	assert.Contains(t, buf.String(), "carts down")
	assert.Contains(t, buf.String(), "pruning the erasure ledger failed")
	assert.Contains(t, buf.String(), "ledger down")
}

func TestRetentionJob_StartPrunesAtOnceAndOnEveryTickUntilTheContextEnds(t *testing.T) {
	store := &fakeRetentionStore{cartPass: make(chan struct{}, 16)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.NewRetentionJob(store, time.Hour, 0, 10, 50, 10*time.Millisecond).Start(ctx)
	}()

	for range 3 {
		select {
		case <-store.cartPass:
		case <-time.After(30 * time.Second):
			t.Fatal("the job did not prune again")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		require.Fail(t, "Start did not return after the context ended")
	}
}
