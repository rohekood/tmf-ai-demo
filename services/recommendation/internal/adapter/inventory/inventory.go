// Package inventory reads the products a customer holds from Product Inventory's TMF637 REST API
// (GET /tmf-api/productInventory/v4/product?relatedParty.id=), a read-only call.
package inventory

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"tmf/services/recommendation/internal/core/domain"
	"tmf/services/recommendation/internal/core/ports"
)

const (
	productPath = "/tmf-api/productInventory/v4/product"
	pageSize    = 500 // the service's maximum
	// maxPages bounds the paging loop against a service that never reports the end.
	maxPages = 20
	// maxBody bounds one page read.
	maxBody = 16 << 20
)

// TokenSource supplies the access token the service presents to Product Inventory as itself (its
// service credential, the OAuth2 client-credentials grant for the scope product:read:any).
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// Client reads holdings over HTTP.
type Client struct {
	base   string
	http   *http.Client
	tokens TokenSource
}

var _ ports.Holdings = (*Client)(nil)

// New returns a Client for Product Inventory at baseURL (no trailing slash needed) that presents
// the token tokens supplies: Product Inventory answers a bearer token only.
func New(baseURL string, h *http.Client, tokens TokenSource) *Client {
	return &Client{base: strings.TrimRight(baseURL, "/"), http: h, tokens: tokens}
}

type product struct {
	Status          string `json:"status"`
	ProductOffering *struct {
		ID string `json:"id"`
	} `json:"productOffering"`
}

// HeldOfferings returns the offering ids of the customer's products, a product that is
// terminated or cancelled not counted. It follows the paging until the total is read.
func (c *Client) HeldOfferings(ctx context.Context, customerID string) ([]string, error) {
	var ids []string
	for page := 0; page < maxPages; page++ {
		products, total, err := c.page(ctx, customerID, page*pageSize)
		if err != nil {
			return nil, err
		}
		for _, p := range products {
			if p.ProductOffering != nil && p.ProductOffering.ID != "" && held(p.Status) {
				ids = append(ids, p.ProductOffering.ID)
			}
		}
		if len(products) == 0 || (page+1)*pageSize >= total {
			return ids, nil
		}
	}
	return nil, fmt.Errorf("%w: product inventory: more than %d pages of products", domain.ErrDependency, maxPages)
}

// held reports whether a product in that status counts as held.
func held(status string) bool {
	switch strings.ToLower(status) {
	case "terminated", "cancelled":
		return false
	}
	return true
}

func (c *Client) page(ctx context.Context, customerID string, offset int) ([]product, int, error) {
	q := url.Values{"relatedParty.id": {customerID}, "limit": {strconv.Itoa(pageSize)}, "offset": {strconv.Itoa(offset)}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+productPath+"?"+q.Encode(), nil)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: product inventory: %w", domain.ErrDependency, err)
	}
	req.Header.Set("Accept", "application/json")
	token, err := c.tokens.Token(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: product inventory: service token: %w", domain.ErrDependency, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: product inventory: %w", domain.ErrDependency, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("%w: product inventory answered %d", domain.ErrDependency, resp.StatusCode)
	}
	var products []product
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(&products); err != nil {
		return nil, 0, fmt.Errorf("%w: product inventory: unreadable reply: %w", domain.ErrDependency, err)
	}
	// A missing or unreadable total reads as "this page was all".
	total, _ := strconv.Atoi(resp.Header.Get("X-Total-Count"))
	return products, total, nil
}
