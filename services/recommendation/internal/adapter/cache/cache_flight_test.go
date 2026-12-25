package cache

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/recommendation/internal/core/domain"
)

const bound = 3 * time.Second

// gated is a catalog whose every call announces itself on entered, then blocks until it is
// released (result), or its ctx ends (the ctx error).
type gated struct {
	mu      sync.Mutex
	calls   int
	entered chan struct{}
	release chan result
}

type result struct {
	offers []domain.Offering
	err    error
}

func newGated() *gated {
	return &gated{entered: make(chan struct{}, 100), release: make(chan result)}
}

func (g *gated) Offerings(ctx context.Context) ([]domain.Offering, error) {
	g.mu.Lock()
	g.calls++
	g.mu.Unlock()
	g.entered <- struct{}{}
	select {
	case r := <-g.release:
		return r.offers, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (g *gated) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls
}

type env struct {
	c       *Catalog
	src     *gated
	waiting chan struct{}
}

func newEnv() *env {
	src := newGated()
	e := &env{src: src, waiting: make(chan struct{}, 100)}
	e.c = NewCatalog(src, time.Minute, time.Now).(*Catalog)
	e.c.waiting = func() { e.waiting <- struct{}{} }
	return e
}

type out struct {
	offers []domain.Offering
	err    error
}

func (e *env) call(ctx context.Context) <-chan out {
	ch := make(chan out, 1)
	go func() {
		o, err := e.c.Offerings(ctx)
		ch <- out{o, err}
	}()
	return ch
}

func recv[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(bound):
		require.FailNow(t, "timed out")
		panic("unreachable")
	}
}

func TestCancelledLeaderDoesNotPoisonLiveFollowers(t *testing.T) {
	e := newEnv()
	leaderCtx, cancel := context.WithCancel(context.Background())
	leader := e.call(leaderCtx)
	recv(t, e.src.entered)
	followers := []<-chan out{e.call(context.Background()), e.call(context.Background())}
	recv(t, e.waiting)
	recv(t, e.waiting)

	cancel()
	assert.ErrorIs(t, recv(t, leader).err, context.Canceled)

	recv(t, e.src.entered) // a follower leads a new flight
	e.src.release <- result{offers: []domain.Offering{{ID: "x"}}}
	for _, f := range followers {
		o := recv(t, f)
		require.NoError(t, o.err)
		assert.Equal(t, "x", o.offers[0].ID)
	}
	assert.Equal(t, 2, e.src.count())
}

func TestFollowerHonoursItsOwnContext(t *testing.T) {
	e := newEnv()
	leader := e.call(context.Background())
	recv(t, e.src.entered)
	ctx, cancel := context.WithCancel(context.Background())
	follower := e.call(ctx)
	recv(t, e.waiting)

	cancel()
	assert.ErrorIs(t, recv(t, follower).err, context.Canceled)

	e.src.release <- result{offers: []domain.Offering{{ID: "x"}}}
	require.NoError(t, recv(t, leader).err)
	assert.Equal(t, 1, e.src.count())
}

func TestOutageCostsOneReadForAllCallers(t *testing.T) {
	const n = 20
	boom := errors.New("catalog down")
	e := newEnv()
	calls := []<-chan out{e.call(context.Background())}
	recv(t, e.src.entered)
	for range n - 1 {
		calls = append(calls, e.call(context.Background()))
	}
	for range n - 1 {
		recv(t, e.waiting)
	}

	e.src.release <- result{err: boom} // one RPC answers everyone
	for _, c := range calls {
		assert.ErrorIs(t, recv(t, c).err, boom)
	}
	assert.Equal(t, 1, e.src.count())
}

func TestInvalidateDuringAFlightKeepsTheStaleReadOut(t *testing.T) {
	e := newEnv()
	first := e.call(context.Background())
	recv(t, e.src.entered)
	e.c.Invalidate()
	e.src.release <- result{offers: []domain.Offering{{ID: "old"}}}
	require.NoError(t, recv(t, first).err)

	second := e.call(context.Background()) // not served from the pre-invalidation read
	recv(t, e.src.entered)
	e.src.release <- result{offers: []domain.Offering{{ID: "new"}}}
	o := recv(t, second)
	require.NoError(t, o.err)
	assert.Equal(t, "new", o.offers[0].ID)
}

func TestCategoriesAreCopiedOnStoreAndOnReturn(t *testing.T) {
	e := newEnv()
	src := []domain.Offering{{ID: "a", Categories: []string{"tv", "mobile"}}}
	first := e.call(context.Background())
	recv(t, e.src.entered)
	e.src.release <- result{offers: src}
	got := recv(t, first).offers
	got[0].Categories[0] = "mutated-by-leader"
	src[0].Categories[1] = "mutated-source"

	later, err := e.c.Offerings(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{"tv", "mobile"}, later[0].Categories)
	later[0].Categories[0] = "mutated-by-reader"
	again, err := e.c.Offerings(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{"tv", "mobile"}, again[0].Categories)
}

func TestFollowersGetPrivateCopies(t *testing.T) {
	e := newEnv()
	leader := e.call(context.Background())
	recv(t, e.src.entered)
	follower := e.call(context.Background())
	recv(t, e.waiting)
	e.src.release <- result{offers: []domain.Offering{{ID: "a", Categories: []string{"tv"}}}}
	l, f := recv(t, leader), recv(t, follower)
	l.offers[0].Categories[0] = "x"
	assert.Equal(t, []string{"tv"}, f.offers[0].Categories)
}

// panicky panics on its first call (after announcing itself and waiting for go), then serves.
type panicky struct {
	mu      sync.Mutex
	calls   int
	entered chan struct{}
	proceed chan struct{}
}

func (p *panicky) Offerings(context.Context) ([]domain.Offering, error) {
	p.mu.Lock()
	p.calls++
	first := p.calls == 1
	p.mu.Unlock()
	if first {
		p.entered <- struct{}{}
		<-p.proceed
		panic("catalog exploded")
	}
	return []domain.Offering{{ID: "ok"}}, nil
}

func TestPanickingCatalogDoesNotWedgeFollowersOrLaterCallers(t *testing.T) {
	src := &panicky{entered: make(chan struct{}, 1), proceed: make(chan struct{})}
	waiting := make(chan struct{}, 10)
	c := NewCatalog(src, time.Minute, time.Now).(*Catalog)
	c.waiting = func() { waiting <- struct{}{} }

	recovered := make(chan any, 1)
	go func() {
		defer func() { recovered <- recover() }()
		_, _ = c.Offerings(context.Background())
	}()
	recv(t, src.entered)

	follower := make(chan out, 1)
	go func() {
		o, err := c.Offerings(context.Background())
		follower <- out{o, err}
	}()
	recv(t, waiting)

	close(src.proceed)
	assert.Equal(t, "catalog exploded", recv(t, recovered)) // the panic reaches the caller
	o := recv(t, follower)                                  // the waiting follower re-led
	require.NoError(t, o.err)
	assert.Equal(t, "ok", o.offers[0].ID)

	c.Invalidate()
	later := make(chan out, 1)
	go func() {
		o, err := c.Offerings(context.Background())
		later <- out{o, err}
	}()
	o = recv(t, later) // a later caller is not wedged
	require.NoError(t, o.err)
	assert.Equal(t, "ok", o.offers[0].ID)
}

func TestPanickedFlightStoresNothing(t *testing.T) {
	src := &panicky{entered: make(chan struct{}, 1), proceed: make(chan struct{})}
	close(src.proceed)
	c := NewCatalog(src, time.Minute, time.Now).(*Catalog)
	require.Panics(t, func() { _, _ = c.Offerings(context.Background()) })
	assert.False(t, c.valid)
	assert.Nil(t, c.flight)
}
