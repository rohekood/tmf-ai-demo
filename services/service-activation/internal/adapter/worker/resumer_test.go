package worker_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-activation/internal/adapter/worker"
)

type fakeResumer struct {
	mu      sync.Mutex
	calls   []time.Time
	limits  []int
	results []error
}

func (f *fakeResumer) Resume(_ context.Context, before time.Time, limit int) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls, f.limits = append(f.calls, before), append(f.limits, limit)
	if err := f.results[(len(f.calls)-1)%len(f.results)]; err != nil {
		return 0, err
	}
	return 2, nil
}

func (f *fakeResumer) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func TestRunResumer_ResumesStaleCommandsEveryIntervalUntilTheContextEnds(t *testing.T) {
	f := &fakeResumer{results: []error{nil, errors.New("db down")}} // a failed run does not stop the loop
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	start := time.Now()
	go func() {
		defer close(done)
		worker.RunResumer(ctx, f, 5*time.Millisecond, time.Hour)
	}()

	require.Eventually(t, func() bool { return f.count() >= 3 }, 5*time.Second, time.Millisecond)
	cancel()
	<-done

	f.mu.Lock()
	defer f.mu.Unlock()
	assert.Equal(t, 50, f.limits[0])
	assert.WithinDuration(t, start.Add(-time.Hour), f.calls[0], 5*time.Second, "commands untouched for staleAfter are resumed")
}
