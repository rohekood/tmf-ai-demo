package http

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"
)

const (
	// productInventoryPath is the TMF637 Product collection of services/product-inventory.
	productInventoryPath = "/tmf-api/productInventory/v4/product"
	// productCustomerFilter is the TMF query parameter that scopes Product Inventory to one customer.
	productCustomerFilter = "relatedParty.id"

	productTimeout = 10 * time.Second
	// maxProductBody bounds what is read back from Product Inventory.
	maxProductBody = 8 << 20
)

// ProductHandler serves the caller's own products (GET /api/me/products[/{id}]).
//
// Product Inventory authenticates its callers (a bearer token, scope-checked): the BFF reads as
// itself, with its own service credential (SetTokenSource) holding product:read:any, because the
// caller's token carries no customer id for Product Inventory to scope by. So this handler is the
// customer-scoping point. The customer id is never read from the request: it is resolved from the
// verified email claim of the JWT (party, then customer) and forwarded as relatedParty.id, so a
// caller can read only products whose related party is their own customer.
type ProductHandler struct {
	me      *MeHandler
	baseURL string
	client  *http.Client
	tokens  TokenSource
	// orderURL is Order Management's base URL for the termination; empty keeps that route off.
	orderURL string
	// terminateTokens is the service credential for the termination (scope order:create:any), kept
	// apart from the read credential so each token carries only the scope its call needs.
	terminateTokens TokenSource
}

// NewProductHandler returns a ProductHandler that is off until Enable is called.
func NewProductHandler(rpc RPCClient) *ProductHandler {
	return &ProductHandler{me: NewMeHandler(rpc), client: &http.Client{}}
}

// Enable sets Product Inventory's base URL; empty leaves the routes off.
func (h *ProductHandler) Enable(baseURL string) { h.baseURL = baseURL }

// SetTokenSource sets the service credential presented to Product Inventory; without one the
// requests carry no token and Product Inventory refuses them.
func (h *ProductHandler) SetTokenSource(ts TokenSource) { h.tokens = ts }

// RegisterRoutes registers the routes when a Product Inventory URL is configured. They are not in
// the public allowlist, so the auth middleware requires a valid JWT.
func (h *ProductHandler) RegisterRoutes(mux *http.ServeMux) {
	if h.baseURL == "" {
		return
	}
	mux.HandleFunc("GET /api/me/products", h.List)
	mux.HandleFunc("GET /api/me/products/{id}", h.Get)
	if h.orderURL != "" {
		mux.HandleFunc("POST /api/me/products/{id}/terminate", h.Terminate)
	}
}

// List answers GET /api/me/products with the caller's products (offset and limit pass through).
func (h *ProductHandler) List(w http.ResponseWriter, r *http.Request) {
	customerID, found, ok := h.customerID(w, r)
	if !ok {
		return
	}
	if !found { // not provisioned yet: no customer, so no products
		writeJSON(w, http.StatusOK, []struct{}{})
		return
	}
	q := url.Values{productCustomerFilter: {customerID}}
	for _, k := range []string{"offset", "limit"} {
		if v, present := r.URL.Query()[k]; present {
			q[k] = v
		}
	}
	h.forward(w, r, productInventoryPath+"?"+q.Encode())
}

// Get answers GET /api/me/products/{id}: 404 for a product that is missing or another customer's.
func (h *ProductHandler) Get(w http.ResponseWriter, r *http.Request) {
	customerID, found, ok := h.customerID(w, r)
	if !ok {
		return
	}
	if !found {
		writeProductNotFound(w)
		return
	}
	q := url.Values{productCustomerFilter: {customerID}}
	h.forward(w, r, productInventoryPath+"/"+url.PathEscape(r.PathValue("id"))+"?"+q.Encode())
}

// customerID resolves the caller's customer from the verified email. ok is false once an error
// response was written; found is false when the caller has no customer yet.
func (h *ProductHandler) customerID(w http.ResponseWriter, r *http.Request) (id string, found, ok bool) {
	return h.me.resolveCallerCustomerID(w, r)
}

// forward GETs pathAndQuery from Product Inventory and relays a 200 or 404; any other outcome is
// a generic 502 (the upstream text is logged, never sent).
func (h *ProductHandler) forward(w http.ResponseWriter, r *http.Request, pathAndQuery string) {
	ctx, cancel := context.WithTimeout(r.Context(), productTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.baseURL+pathAndQuery, nil)
	if err != nil {
		writeProductUpstreamFailure(w, err)
		return
	}
	if h.tokens != nil {
		token, err := h.tokens.Token(ctx)
		if err != nil {
			writeProductUpstreamFailure(w, err)
			return
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		writeProductUpstreamFailure(w, err)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProductBody))
	if err != nil {
		writeProductUpstreamFailure(w, err)
		return
	}
	switch resp.StatusCode {
	case http.StatusOK:
		for _, name := range []string{"X-Total-Count", "X-Result-Count"} {
			if n := resp.Header.Get(name); n != "" {
				w.Header().Set(name, n)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	case http.StatusNotFound:
		writeProductNotFound(w)
	case http.StatusBadRequest:
		writeBadRequest(w, "Invalid paging parameters")
	default:
		writeProductUpstreamFailure(w, errors.New("product inventory answered "+resp.Status))
	}
}

func writeProductNotFound(w http.ResponseWriter) {
	writeJSON(w, http.StatusNotFound, rpcFailureBody{Error: "Product not found", CorrelationID: uuid.New().String()})
}

func writeProductUpstreamFailure(w http.ResponseWriter, err error) {
	id := uuid.New().String()
	slog.Error("product inventory request failed", "correlation_id", id, "error", err)
	writeJSON(w, http.StatusBadGateway, rpcFailureBody{Error: "Failed to read products. Reference: " + id, CorrelationID: id})
}
