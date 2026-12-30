// Package cache holds a decorator that keeps the catalog read for a short time, so a burst of
// recommendation requests reads the catalog over RPC once instead of once per request.
package cache

import (
	"context"
	"slices"
	"sync"
	"time"

	"tmf/services/recommendation/internal/core/domain"
	"tmf/services/recommendation/internal/core/ports"
)

// Catalog is a ports.Catalog that serves the last successful read until it is ttl old.
//
// Invalidation is by age: a change in the catalog (a price, a lifecycle status, an offering's
// validity window) shows in the recommendations after at most ttl. A failed read is never
// cached and never replaced by an older answer (the caller sees the error, as without the
// cache), and Invalidate drops the entry at once.
//
// Concurrent callers on an empty or expired entry share one read (a single flight): the first
// caller (the leader) reads the catalog with its own ctx and the others (followers) wait for it
// without holding any lock. Followers get the leader's result, its error included, for that
// flight, so an outage costs one RPC, not one per caller. Each follower honours its own ctx
// while waiting. If the leader's own ctx is cancelled the flight is abandoned: its error is
// not shared, and the live followers read again (one of them leads a new flight).
//
// If the leader panics (in the read or while storing it), the flight is abandoned the same way
// (nothing is stored, the followers read again) and the panic propagates to the leader's caller.
//
// Invalidate detaches the running flight: callers that arrive after it start a fresh read, so
// none gets data read before the Invalidate. Callers already waiting on the old flight keep its
// result, which is not stored.
//
// Offerings are copied deeply (Categories included) when stored and when returned, so callers
// may modify what they get.
type Catalog struct {
	next ports.Catalog
	ttl  time.Duration
	now  func() time.Time

	// waiting is called by a follower just before it blocks (a test hook).
	waiting func()

	mu      sync.Mutex
	offers  []domain.Offering
	expires time.Time
	valid   bool
	gen     int // bumped by Invalidate, so a flight that started before it is not stored
	flight  *flight
}

// flight is one read of the catalog shared by the callers that arrived while it ran.
type flight struct {
	done      chan struct{} // closed when the result is set
	offers    []domain.Offering
	err       error
	abandoned bool // the leader's ctx was cancelled: err belongs to the leader alone
}

var _ ports.Catalog = (*Catalog)(nil)

// NewCatalog caches next for ttl; a ttl of zero or less returns next itself (no caching). now is
// the clock (time.Now in production).
func NewCatalog(next ports.Catalog, ttl time.Duration, now func() time.Time) ports.Catalog {
	if ttl <= 0 {
		return next
	}
	return &Catalog{next: next, ttl: ttl, now: now, waiting: func() {}}
}

// Offerings returns the cached read while it is fresh, else reads and caches again.
func (c *Catalog) Offerings(ctx context.Context) ([]domain.Offering, error) {
	for {
		c.mu.Lock()
		if c.valid && c.now().Before(c.expires) {
			offers := cloneOfferings(c.offers)
			c.mu.Unlock()
			return offers, nil
		}
		f := c.flight
		if f == nil {
			f = &flight{done: make(chan struct{})}
			c.flight = f
			gen := c.gen
			c.mu.Unlock()
			return c.lead(ctx, f, gen)
		}
		c.mu.Unlock()

		c.waiting()
		select {
		case <-f.done:
			if !f.abandoned {
				return cloneOfferings(f.offers), f.err
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// lead reads the catalog for the flight f and publishes the result to its followers. Whatever
// happens (a result, an error, a panic in the read or while storing), the deferred release
// detaches f (if Invalidate has not already) and closes f.done, so followers are never left
// waiting; f counts as abandoned unless settle completed.
func (c *Catalog) lead(ctx context.Context, f *flight, gen int) ([]domain.Offering, error) {
	f.abandoned = true // read by followers only after f.done is closed
	defer func() {
		c.mu.Lock()
		if c.flight == f {
			c.flight = nil
		}
		c.mu.Unlock()
		close(f.done)
	}()
	offers, err := c.next.Offerings(ctx)
	return c.settle(ctx, f, gen, offers, err)
}

// settle records the finished read in f and, when no Invalidate happened since f started,
// in the cache. A flight that Invalidate detached never touches the cache: a fresher flight
// may already own it.
func (c *Catalog) settle(ctx context.Context, f *flight, gen int, offers []domain.Offering, err error) ([]domain.Offering, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	current := gen == c.gen
	if err != nil {
		if current {
			c.valid, c.offers = false, nil
		}
		f.err, f.abandoned = err, ctx.Err() != nil
		return nil, err
	}
	f.offers = cloneOfferings(offers)
	if current {
		c.offers, c.valid, c.expires = cloneOfferings(offers), true, c.now().Add(c.ttl)
	}
	f.abandoned = false
	return cloneOfferings(offers), nil
}

// Invalidate drops the cached read and detaches the running flight, so a caller arriving after
// it starts a fresh read instead of joining one that began before the change. Callers already
// waiting on the detached flight still get its result; it is not stored.
func (c *Catalog) Invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.valid, c.offers = false, nil
	c.flight = nil
	c.gen++
}

// cloneOfferings copies the offerings and their Categories.
func cloneOfferings(in []domain.Offering) []domain.Offering {
	out := slices.Clone(in)
	for i := range out {
		out[i].Categories = slices.Clone(out[i].Categories)
	}
	return out
}
