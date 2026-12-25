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
// cache), and Invalidate drops the entry at once. Concurrent callers on an empty or expired
// entry share one read: they wait on the lock while the first one fetches.
type Catalog struct {
	next ports.Catalog
	ttl  time.Duration
	now  func() time.Time

	mu      sync.Mutex
	offers  []domain.Offering
	expires time.Time
	valid   bool
}

var _ ports.Catalog = (*Catalog)(nil)

// NewCatalog caches next for ttl; a ttl of zero or less returns next itself (no caching). now is
// the clock (time.Now in production).
func NewCatalog(next ports.Catalog, ttl time.Duration, now func() time.Time) ports.Catalog {
	if ttl <= 0 {
		return next
	}
	return &Catalog{next: next, ttl: ttl, now: now}
}

// Offerings returns the cached read while it is fresh, else reads and caches again.
func (c *Catalog) Offerings(ctx context.Context) ([]domain.Offering, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.valid && c.now().Before(c.expires) {
		return slices.Clone(c.offers), nil
	}
	offers, err := c.next.Offerings(ctx)
	if err != nil {
		c.valid, c.offers = false, nil
		return nil, err
	}
	c.offers, c.valid, c.expires = slices.Clone(offers), true, c.now().Add(c.ttl)
	return offers, nil
}

// Invalidate drops the cached read; the next call reads the catalog.
func (c *Catalog) Invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.valid, c.offers = false, nil
}
