package usecase

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/account-payment/internal/core/ports"
)

type fakeRetention struct {
	mu     sync.Mutex
	calls  int
	months int
	res    ports.RetentionResult
	err    error
}

func (f *fakeRetention) PurgeErased(_ context.Context, months int) (ports.RetentionResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.months = months
	return f.res, f.err
}

func (f *fakeRetention) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func TestPurgeErasedRun(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	store := &fakeRetention{res: ports.RetentionResult{Payments: 2, Accounts: 1}}
	require.NoError(t, NewPurgeErased(store, 84, logger).Run(context.Background()))
	assert.Equal(t, 84, store.months)

	require.NoError(t, NewPurgeErased(&fakeRetention{}, 84, logger).Run(context.Background()), "nothing to delete is quiet")

	boom := errors.New("boom")
	err := NewPurgeErased(&fakeRetention{err: boom}, 84, logger).Run(context.Background())
	require.ErrorIs(t, err, boom)
}

func TestPurgeErasedRunEveryRepeatsAndStops(t *testing.T) {
	store := &fakeRetention{err: errors.New("db down")}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		NewPurgeErased(store, 84, slog.New(slog.DiscardHandler)).RunEvery(ctx, 5*time.Millisecond)
		close(done)
	}()
	require.Eventually(t, func() bool { return store.Calls() >= 3 }, 5*time.Second, 5*time.Millisecond, "a failed run is tried again")
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RunEvery did not stop")
	}
}
