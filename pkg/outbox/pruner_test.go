package outbox_test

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

	"tmf/pkg/outbox"
)

// fakeStore records the cutoffs it is asked to prune published outbox rows before.
type fakeStore struct {
	mu      sync.Mutex
	cutoffs []time.Time
	removed int64
	err     error
}

func (s *fakeStore) PruneOutbox(_ context.Context, before time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cutoffs = append(s.cutoffs, before)
	return s.removed, s.err
}

func (s *fakeStore) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.cutoffs)
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureLogs(t *testing.T) *syncBuffer {
	t.Helper()
	out := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(out, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return out
}

func TestPruner_PrunesRowsOlderThanTheRetention(t *testing.T) {
	store := &fakeStore{removed: 4}
	logs := captureLogs(t)
	before := time.Now()

	outbox.NewPruner(store, 48*time.Hour, time.Hour).Prune(context.Background())

	require.Len(t, store.cutoffs, 1)
	assert.WithinDuration(t, before.Add(-48*time.Hour), store.cutoffs[0], 5*time.Second)
	assert.Contains(t, logs.String(), "pruned published outbox rows")
}

func TestPruner_LogsAFailureAndStaysQuietWhenNothingWasRemoved(t *testing.T) {
	logs := captureLogs(t)
	outbox.NewPruner(&fakeStore{err: errors.New("db down")}, time.Hour, time.Hour).Prune(context.Background())
	assert.Contains(t, logs.String(), "pruning published outbox rows failed")
	assert.NotContains(t, logs.String(), "pruned published outbox rows")

	logs = captureLogs(t)
	outbox.NewPruner(&fakeStore{}, time.Hour, time.Hour).Prune(context.Background())
	assert.NotContains(t, logs.String(), "pruned published outbox rows")
	assert.NotContains(t, logs.String(), "failed")
}

// A pass cut short because the service is shutting down (the context ended) is a clean stop, never an
// ERROR line; a failure on a live context still is.
func TestPruner_ACancelledContextIsACleanStopNotAnError(t *testing.T) {
	logs := captureLogs(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	outbox.NewPruner(&fakeStore{err: context.Canceled}, time.Hour, time.Hour).Prune(ctx)
	assert.NotContains(t, logs.String(), "level=ERROR")
	assert.NotContains(t, logs.String(), "failed")

	logs = captureLogs(t)
	outbox.NewPruner(&fakeStore{err: context.Canceled}, time.Hour, time.Hour).Prune(context.Background())
	assert.Contains(t, logs.String(), "level=ERROR")
	assert.Contains(t, logs.String(), "pruning published outbox rows failed")
}

func TestPruner_StartPrunesAtOnceThenOnEveryTickUntilStopped(t *testing.T) {
	store := &fakeStore{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		outbox.NewPruner(store, time.Hour, 20*time.Millisecond).Start(ctx)
	}()

	require.Eventually(t, func() bool { return store.calls() >= 3 }, 5*time.Second, 10*time.Millisecond, "an immediate pass and then ticks")
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after its context ended")
	}
}
