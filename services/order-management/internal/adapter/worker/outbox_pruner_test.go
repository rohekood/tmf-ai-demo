package worker_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"tmf/services/order-management/internal/adapter/worker"
	"tmf/services/order-management/internal/core/ports"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// outboxPruneRepo records the cutoffs it is asked to prune published outbox rows before.
type outboxPruneRepo struct {
	ports.Repository
	mu      sync.Mutex
	cutoffs []time.Time
	removed int64
	err     error
}

func (r *outboxPruneRepo) PruneOutbox(_ context.Context, before time.Time) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cutoffs = append(r.cutoffs, before)
	return r.removed, r.err
}

func (r *outboxPruneRepo) calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.cutoffs)
}

func TestOutboxPruner_PrunesRowsOlderThanTheRetention(t *testing.T) {
	repo := &outboxPruneRepo{removed: 4}
	logs := captureLogs(t)
	before := time.Now()

	worker.NewOutboxPruner(repo, 48*time.Hour, time.Hour).Prune(context.Background())

	require.Len(t, repo.cutoffs, 1)
	assert.WithinDuration(t, before.Add(-48*time.Hour), repo.cutoffs[0], 5*time.Second)
	assert.Contains(t, logs.String(), "pruned published outbox rows")
}

func TestOutboxPruner_LogsAFailureAndStaysQuietWhenNothingWasRemoved(t *testing.T) {
	logs := captureLogs(t)
	worker.NewOutboxPruner(&outboxPruneRepo{err: errors.New("db down")}, time.Hour, time.Hour).Prune(context.Background())
	assert.Contains(t, logs.String(), "pruning published outbox rows failed")
	assert.NotContains(t, logs.String(), "pruned published outbox rows")

	logs = captureLogs(t)
	worker.NewOutboxPruner(&outboxPruneRepo{}, time.Hour, time.Hour).Prune(context.Background())
	assert.NotContains(t, logs.String(), "pruned published outbox rows")
	assert.NotContains(t, logs.String(), "failed")
}

func TestOutboxPruner_StartPrunesAtOnceThenOnEveryTickUntilStopped(t *testing.T) {
	repo := &outboxPruneRepo{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.NewOutboxPruner(repo, time.Hour, 20*time.Millisecond).Start(ctx)
	}()

	require.Eventually(t, func() bool { return repo.calls() >= 3 }, 5*time.Second, 10*time.Millisecond, "an immediate pass and then ticks")
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after its context ended")
	}
}
