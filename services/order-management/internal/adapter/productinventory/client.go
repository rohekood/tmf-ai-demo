// Package productinventory is the HTTP adapter of ports.ProductDirectory: it reads one product from
// Product Inventory's TMF637 API (GET /tmf-api/productInventory/v4/product/{id}) with the service's
// own credential (OAuth2 client credentials, scope product:read:any).
package productinventory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"tmf/services/order-management/internal/core/domain"
	"tmf/services/order-management/internal/core/ports"
)

// ProductPath is the TMF637 Product collection.
const ProductPath = "/tmf-api/productInventory/v4/product"

// maxBody bounds a product document.
const maxBody = 1 << 20

// TokenSource supplies the access token the service presents to Product Inventory as itself.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// Client reads products over HTTP.
type Client struct {
	base   string
	http   *http.Client
	tokens TokenSource
}

var _ ports.ProductDirectory = (*Client)(nil)

// New returns a Client for Product Inventory at baseURL that presents the token tokens supplies.
func New(baseURL string, h *http.Client, tokens TokenSource) *Client {
	return &Client{base: strings.TrimRight(baseURL, "/"), http: h, tokens: tokens}
}

type productDoc struct {
	ID              string `json:"id"`
	Status          string `json:"status"`
	ProductOffering *struct {
		ID string `json:"id"`
	} `json:"productOffering"`
	RelatedParty []struct {
		ID   string `json:"id"`
		Role string `json:"role"`
	} `json:"relatedParty"`
	ProductOrderItem []struct {
		OrderID     string `json:"productOrderId"`
		OrderItemID string `json:"orderItemId"`
	} `json:"productOrderItem"`
}

// Product returns the product with the id. A 404 is domain.ErrProductNotFound; any other failure
// (no token, no answer, another status, an unreadable document) wraps
// domain.ErrProductInventoryUnavailable.
func (c *Client) Product(ctx context.Context, id string) (domain.OwnedProduct, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+ProductPath+"/"+url.PathEscape(id), nil)
	if err != nil {
		return domain.OwnedProduct{}, unavailable(err)
	}
	req.Header.Set("Accept", "application/json")
	token, err := c.tokens.Token(ctx)
	if err != nil {
		return domain.OwnedProduct{}, unavailable(fmt.Errorf("service token: %w", err))
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.http.Do(req)
	if err != nil {
		return domain.OwnedProduct{}, unavailable(err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return domain.OwnedProduct{}, domain.ErrProductNotFound
	default:
		return domain.OwnedProduct{}, unavailable(fmt.Errorf("answered %d", resp.StatusCode))
	}
	var doc productDoc
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(&doc); err != nil {
		return domain.OwnedProduct{}, unavailable(fmt.Errorf("unreadable reply: %w", err))
	}
	if doc.ID == "" || len(doc.ProductOrderItem) == 0 {
		return domain.OwnedProduct{}, unavailable(errors.New("the product has no id or no order item"))
	}
	p := domain.OwnedProduct{
		ID: doc.ID, Status: doc.Status, OrderID: doc.ProductOrderItem[0].OrderID, OrderItemID: doc.ProductOrderItem[0].OrderItemID,
	}
	if doc.ProductOffering != nil {
		p.OfferingID = doc.ProductOffering.ID
	}
	for _, party := range doc.RelatedParty {
		if party.Role == "customer" {
			p.CustomerID = party.ID
		}
	}
	return p, nil
}

func unavailable(err error) error {
	return fmt.Errorf("%w: %w", domain.ErrProductInventoryUnavailable, err)
}
