package worker_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/billing-invoicing/internal/adapter/worker"
)

// passes answers the collector's passes from a script and counts them.
type passes struct {
	mu     sync.Mutex
	script []int
	errAt  int
	calls  int
	called chan struct{}
}

func (p *passes) CollectDue(context.Context) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	n := 0
	if p.calls <= len(p.script) {
		n = p.script[p.calls-1]
	}
	select {
	case p.called <- struct{}{}:
	default:
	}
	if p.errAt == p.calls {
		return 0, errors.New("db down")
	}
	return n, nil
}

func (p *passes) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func run(t *testing.T, p *passes, interval time.Duration) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.NewCollectionWorker(p, interval).Start(ctx)
	}()
	return func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("the worker did not stop with its context")
		}
	}
}

func TestCollectionWorker_PassesRunAtOnceAndUntilNothingIsDue(t *testing.T) {
	p := &passes{script: []int{3, 2, 0}, called: make(chan struct{}, 16)}
	stop := run(t, p, time.Hour)
	defer stop()
	require.Eventually(t, func() bool { return p.count() == 3 }, 5*time.Second, 5*time.Millisecond, "claims until a pass finds nothing")
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, 3, p.count(), "then it waits for the next tick")
}

func TestCollectionWorker_LooksAgainEveryInterval(t *testing.T) {
	p := &passes{called: make(chan struct{}, 16)}
	stop := run(t, p, 10*time.Millisecond)
	defer stop()
	require.Eventually(t, func() bool { return p.count() >= 4 }, 5*time.Second, 5*time.Millisecond)
}

func TestCollectionWorker_AFailedPassIsLoggedAndTheNextTickTriesAgain(t *testing.T) {
	p := &passes{script: []int{5}, errAt: 2, called: make(chan struct{}, 16)}
	stop := run(t, p, 10*time.Millisecond)
	defer stop()
	require.Eventually(t, func() bool { return p.count() >= 4 }, 5*time.Second, 5*time.Millisecond, "an error stops the drain, not the worker")
}

func TestCollectionWorker_StopsWithItsContextAndRunsNoPassAfterIt(t *testing.T) {
	p := &passes{script: []int{1, 1, 1, 1, 1, 1, 1, 1, 1, 1}, called: make(chan struct{}, 16)}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.NewCollectionWorker(p, time.Hour).Start(ctx)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("did not stop")
	}
	assert.Zero(t, p.count(), "a worker started with a finished context claims nothing")
}
