package rpc

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"tmf/services/qualification/internal/core/domain"
	"tmf/services/qualification/internal/core/ports"
)

// missRefreshInterval is the shortest gap between two category list RPCs caused by a miss
// (an empty list, or a name the cached list lacks).
const missRefreshInterval = 3 * time.Second

// defaultListTimeout bounds the detached category list RPC: WithoutCancel drops the
// caller's deadline and the RPC client has none of its own, so a lost reply would
// otherwise keep the singleflight key busy forever.
const defaultListTimeout = 5 * time.Second

// CategoryResolvingCatalogClient decorates a CatalogClient so callers can pass a category
// name (the qualification default "Fiber", a categoryFilter entry): the name is resolved to
// the category id through query.catalog.category.list, and offerings are then queried by id
// (offerings reference categories by id). The name to id map is cached for a TTL; a miss
// refreshes it at most once per missRefreshInterval, so a new category shows up within seconds.
type CategoryResolvingCatalogClient struct {
	next ports.CatalogClient
	rpc  Requester
	ttl  time.Duration
	now  func() time.Time

	listTimeout time.Duration

	flight singleflight.Group

	mu        sync.Mutex
	ids       map[string]string
	fetchedAt time.Time
}

// CategoryResolverOption customizes a CategoryResolvingCatalogClient.
type CategoryResolverOption func(*CategoryResolvingCatalogClient)

// WithListTimeout overrides the deadline of the category list RPC (default 5s).
func WithListTimeout(d time.Duration) CategoryResolverOption {
	return func(c *CategoryResolvingCatalogClient) { c.listTimeout = d }
}

func NewCategoryResolvingCatalogClient(next ports.CatalogClient, rpc Requester, ttl time.Duration, now func() time.Time, opts ...CategoryResolverOption) *CategoryResolvingCatalogClient {
	c := &CategoryResolvingCatalogClient{next: next, rpc: rpc, ttl: ttl, now: now, listTimeout: defaultListTimeout}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// GetOffersByCategory returns no offers (not an error) for a name no category carries, and
// an error when the category list cannot be fetched.
func (c *CategoryResolvingCatalogClient) GetOffersByCategory(ctx context.Context, category string) ([]domain.EligibleCategory, error) {
	id, err := c.resolve(ctx, category)
	if err != nil {
		return nil, err
	}
	if id == "" {
		return []domain.EligibleCategory{}, nil
	}
	return c.next.GetOffersByCategory(ctx, id)
}

func (c *CategoryResolvingCatalogClient) resolve(ctx context.Context, name string) (string, error) {
	if id, ok := c.cached(name); ok {
		return id, nil
	}
	// One list RPC is shared by every caller that misses at the same time. The RPC runs on
	// a context detached from any single caller (so one caller's cancellation does not fail
	// the others) but bounded by listTimeout so a lost reply cannot hold the key forever;
	// each caller stops waiting as soon as its own ctx is done.
	detached := context.WithoutCancel(ctx)
	ch := c.flight.DoChan("category.list", func() (any, error) {
		// A caller that missed the cache before an earlier flight stored its result can
		// start a second flight after the key was released: re-check so it is a no-op.
		if _, ok := c.cached(name); ok {
			return nil, nil
		}
		listCtx, cancel := context.WithTimeout(detached, c.listTimeout)
		defer cancel()
		return nil, c.refresh(listCtx)
	})
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return "", res.Err
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ids[name], nil
}

// cached reports whether the answer for name can be served without a list RPC: a known
// name within the TTL, or any name (known or not) while a refresh happened less than
// missRefreshInterval ago, which rate-limits refresh-on-miss and keeps an empty list or a
// not-yet-created category from being cached for the full TTL.
func (c *CategoryResolvingCatalogClient) cached(name string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ids == nil {
		return "", false
	}
	age := c.now().Sub(c.fetchedAt)
	id, found := c.ids[name]
	if age < c.ttl && (found || age < missRefreshInterval) {
		return id, true
	}
	return "", false
}

func (c *CategoryResolvingCatalogClient) refresh(ctx context.Context) error {
	respBytes, err := c.rpc.Request(ctx, "query.catalog.category.list", map[string]any{})
	if err != nil {
		return fmt.Errorf("list categories: %w", err)
	}
	var categories []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(respBytes, &categories); err != nil {
		return fmt.Errorf("decode category list: %w", err)
	}
	ids := make(map[string]string, len(categories))
	for _, cat := range categories {
		if _, dup := ids[cat.Name]; !dup {
			ids[cat.Name] = cat.ID
		}
	}
	c.mu.Lock()
	c.ids, c.fetchedAt = ids, c.now()
	c.mu.Unlock()
	return nil
}
