package worker_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"tmf/services/quote/internal/adapter/worker"
	"tmf/services/quote/internal/core/ports"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pruneRepo records the cutoffs it is asked to prune before.
type pruneRepo struct {
	ports.Repository
	mu      sync.Mutex
	cutoffs []time.Time
	removed int64
	err     error
}

func (r *pruneRepo) PruneCartReplicas(_ context.Context, before time.Time) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cutoffs = append(r.cutoffs, before)
	return r.removed, r.err
}

func (r *pruneRepo) calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.cutoffs)
}

func TestCartReplicaPruner_PrunesRowsOlderThanTheTTL(t *testing.T) {
	repo := &pruneRepo{removed: 3}
	logs := captureLogs(t)
	before := time.Now()

	worker.NewCartReplicaPruner(repo, 24*time.Hour, time.Hour).Prune(context.Background())

	require.Len(t, repo.cutoffs, 1)
	assert.WithinDuration(t, before.Add(-24*time.Hour), repo.cutoffs[0], 5*time.Second)
	assert.Contains(t, logs.String(), "pruned replica rows")
}

func TestCartReplicaPruner_LogsAFailureAndStaysQuietWhenNothingWasRemoved(t *testing.T) {
	logs := captureLogs(t)
	worker.NewCartReplicaPruner(&pruneRepo{err: errors.New("db down")}, time.Hour, time.Hour).Prune(context.Background())
	assert.Contains(t, logs.String(), "pruning cart replicas failed")
	assert.NotContains(t, logs.String(), "pruned replica rows")

	logs = captureLogs(t)
	worker.NewCartReplicaPruner(&pruneRepo{}, time.Hour, time.Hour).Prune(context.Background())
	assert.NotContains(t, logs.String(), "pruned replica rows")
	assert.NotContains(t, logs.String(), "failed")
}

func TestCartReplicaPruner_StartPrunesAtOnceThenOnEveryTickUntilStopped(t *testing.T) {
	repo := &pruneRepo{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.NewCartReplicaPruner(repo, time.Hour, 20*time.Millisecond).Start(ctx)
	}()

	require.Eventually(t, func() bool { return repo.calls() >= 3 }, 5*time.Second, 10*time.Millisecond, "an immediate pass and then ticks")
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after its context ended")
	}
}
