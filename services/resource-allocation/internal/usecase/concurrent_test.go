package usecase_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/resource-allocation/internal/core/domain"
	"tmf/services/resource-allocation/internal/usecase"
)

// syncTM runs the function directly and is safe for concurrent use.
type syncTM struct{}

func (syncTM) Run(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }

// readsInv is an inventory whose Pool is answered by a function and whose administration adds
// nothing; safe for concurrent use.
type readsInv struct {
	*fakeInv
	read func(call int) domain.Pool
	mu   sync.Mutex
	n    int
}

func (r *readsInv) Pool(_ context.Context, id string) (domain.Pool, error) {
	r.mu.Lock()
	r.n++
	call := r.n
	r.mu.Unlock()
	p := r.read(call)
	p.SpecificationID = id
	return p, nil
}

func (*readsInv) AddPoolResource(_ context.Context, id, value string) (domain.PoolResource, error) {
	return domain.PoolResource{ID: "r-" + value, SpecificationID: id, Value: value}, nil
}

func newReadsSvc(inv *readsInv) *usecase.Service {
	r := newFakeRepo()
	r.specKnown = true
	return usecase.New(r, syncTM{}, &fakePub{}, inv, usecase.WithPoolAdmin(inv))
}

// Parallel crossers: many calls find the same pool low at once, and exactly one of them warns.
func TestCapacityAlert_ParallelCrossersWarnExactlyOnce(t *testing.T) {
	logs := captureLog(t)
	inv := &readsInv{fakeInv: newFakeInv(), read: func(int) domain.Pool { return domain.Pool{Total: 10, Allocated: 9} }}
	svc := newReadsSvc(inv)

	const crossers = 32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < crossers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := svc.AddPoolResource(context.Background(), "RS_PORT", "x")
			assert.NoError(t, err)
		}()
	}
	close(start)
	wg.Wait()

	assert.Equal(t, crossers, inv.n)
	assert.Equal(t, 1, strings.Count(logs.String(), "resource pool low"))
}

// A read that began first but ends last holds an outdated state: it must neither flip the pool
// back to low nor warn about a crossing the pool has already recovered from.
func TestCapacityAlert_ALateStaleReadDoesNotFlipTheState(t *testing.T) {
	logs := captureLog(t)
	firstStarted, releaseFirst := make(chan struct{}), make(chan struct{})
	inv := &readsInv{fakeInv: newFakeInv()}
	inv.read = func(call int) domain.Pool {
		if call == 1 {
			close(firstStarted)
			<-releaseFirst // answers last, with the old (low) state
			return domain.Pool{Total: 10, Allocated: 9}
		}
		return domain.Pool{Total: 10, Allocated: 2}
	}
	svc := newReadsSvc(inv)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := svc.AddPoolResource(context.Background(), "RS_PORT", "a")
		assert.NoError(t, err)
	}()
	<-firstStarted
	_, err := svc.AddPoolResource(context.Background(), "RS_PORT", "b") // the younger read: not low
	require.NoError(t, err)
	close(releaseFirst)
	wg.Wait()
	assert.Zero(t, strings.Count(logs.String(), "resource pool low"), "the stale low read is dropped")

	// The state is "not low": a real crossing afterwards warns.
	inv.read = func(int) domain.Pool { return domain.Pool{Total: 10, Allocated: 9} }
	_, err = svc.AddPoolResource(context.Background(), "RS_PORT", "c")
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(logs.String(), "resource pool low"))
}
