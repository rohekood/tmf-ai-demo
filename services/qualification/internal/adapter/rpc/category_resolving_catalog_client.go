package rpc

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"tmf/services/qualification/internal/core/domain"
	"tmf/services/qualification/internal/core/ports"
)

// CategoryResolvingCatalogClient decorates a CatalogClient so callers can pass a category
// name (the qualification default "Fiber", a categoryFilter entry): the name is resolved to
// the category id through query.catalog.category.list, and offerings are then queried by id
// (offerings reference categories by id). The name to id map is cached for a TTL, so a new
// category shows up after at most one TTL.
type CategoryResolvingCatalogClient struct {
	next ports.CatalogClient
	rpc  Requester
	ttl  time.Duration
	now  func() time.Time

	mu        sync.Mutex
	ids       map[string]string
	fetchedAt time.Time
}

func NewCategoryResolvingCatalogClient(next ports.CatalogClient, rpc Requester, ttl time.Duration, now func() time.Time) *CategoryResolvingCatalogClient {
	return &CategoryResolvingCatalogClient{next: next, rpc: rpc, ttl: ttl, now: now}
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
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.ids == nil || c.now().Sub(c.fetchedAt) >= c.ttl {
		respBytes, err := c.rpc.Request(ctx, "query.catalog.category.list", map[string]any{})
		if err != nil {
			return "", fmt.Errorf("list categories: %w", err)
		}
		var categories []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		if err := json.Unmarshal(respBytes, &categories); err != nil {
			return "", fmt.Errorf("decode category list: %w", err)
		}
		ids := make(map[string]string, len(categories))
		for _, cat := range categories {
			if _, dup := ids[cat.Name]; !dup {
				ids[cat.Name] = cat.ID
			}
		}
		c.ids, c.fetchedAt = ids, c.now()
	}
	return c.ids[name], nil
}
