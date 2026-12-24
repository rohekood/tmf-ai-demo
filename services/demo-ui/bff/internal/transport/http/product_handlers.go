package http

import (
	"context"
	"encoding/json"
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
// Product Inventory has no authentication of its own: it trusts the cluster network and scopes
// by the relatedParty.id query parameter. This handler is the enforcement point. The customer id
// is never read from the request: it is resolved from the verified email claim of the JWT (party,
// then customer) and forwarded as relatedParty.id, so a caller can read only products whose
// related party is their own customer. Product Inventory must therefore stay reachable only
// from inside the cluster / compose network.
type ProductHandler struct {
	me      *MeHandler
	baseURL string
	client  *http.Client
}

// NewProductHandler returns a ProductHandler that is off until Enable is called.
func NewProductHandler(rpc RPCClient) *ProductHandler {
	return &ProductHandler{me: NewMeHandler(rpc), client: &http.Client{}}
}

// Enable sets Product Inventory's base URL; empty leaves the routes off.
func (h *ProductHandler) Enable(baseURL string) { h.baseURL = baseURL }

// RegisterRoutes registers the routes when a Product Inventory URL is configured. They are not in
// the public allowlist, so the auth middleware requires a valid JWT.
func (h *ProductHandler) RegisterRoutes(mux *http.ServeMux) {
	if h.baseURL == "" {
		return
	}
	mux.HandleFunc("GET /api/me/products", h.List)
	mux.HandleFunc("GET /api/me/products/{id}", h.Get)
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
	email, verified := h.me.resolveEmail(r)
	if !verified {
		http.Error(w, "Verified email required", http.StatusUnauthorized)
		return "", false, false
	}
	ctx, cancel := context.WithTimeout(r.Context(), customerRPCTimeout)
	defer cancel()
	headers := getHeaders(r)

	partyID, found, err := h.me.findPartyByEmail(ctx, email, headers)
	if err != nil {
		writeRPCFailure(w, "resolve party", err)
		return "", false, false
	}
	if !found {
		return "", false, true
	}
	customer, found, err := h.me.findCustomerByPartyID(ctx, partyID, headers)
	if err != nil {
		writeRPCFailure(w, "resolve customer", err)
		return "", false, false
	}
	if !found {
		return "", false, true
	}
	var c struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(customer, &c); err != nil || c.ID == "" {
		// Never forward an empty scope: Product Inventory would refuse it, and a guess is worse.
		writeRPCFailure(w, "resolve customer", errors.New("customer reply has no id"))
		return "", false, false
	}
	return c.ID, true, true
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
