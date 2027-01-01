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
	// productOrderPath is the TMF622 ProductOrder collection of services/order-management.
	productOrderPath = "/tmf-api/productOrderingManagement/v4/productOrder"
	// customerRole is the relatedParty role that marks an order's owner.
	customerRole = "customer"

	orderReadTimeout = 10 * time.Second
	// maxOrderBody bounds what is read back from Order Management.
	maxOrderBody = 8 << 20
)

// TokenSource supplies the access token the BFF presents to a backend API as itself (a service
// credential, the OAuth2 client-credentials grant), not the caller's token.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// MeOrderHandler serves the caller's own TMF622 productOrder (GET /api/me/orders/{id}).
//
// Order Management authenticates its callers (a bearer token, scope-checked): the BFF reads as
// itself, with its own service credential (SetTokenSource) holding order:read:any, because the
// caller's token carries no customer id for Order Management to scope by. So this handler stays the
// customer-scoping point: the order is relayed only when its customer relatedParty is the caller's
// customer, resolved from the verified email claim of the JWT. Another customer's order, an unowned
// order, an unknown id and a caller with no customer all answer the same 404, so the route does not
// reveal which order ids exist.
type MeOrderHandler struct {
	me      *MeHandler
	baseURL string
	client  *http.Client
	tokens  TokenSource
	// cancelTokens is the service credential for the cancel (scope order:cancel:any), kept apart from
	// the read credential so each token carries only the scope its call needs.
	cancelTokens TokenSource
}

// NewMeOrderHandler returns a MeOrderHandler that is off until Enable is called.
func NewMeOrderHandler(rpc RPCClient) *MeOrderHandler {
	return &MeOrderHandler{me: NewMeHandler(rpc), client: &http.Client{}}
}

// Enable sets Order Management's base URL; empty leaves the route off.
func (h *MeOrderHandler) Enable(baseURL string) { h.baseURL = baseURL }

// SetTokenSource sets the service credential presented to Order Management; without one the
// BFF fails closed and sends nothing.
func (h *MeOrderHandler) SetTokenSource(ts TokenSource) { h.tokens = ts }

// RegisterRoutes registers the route when an Order Management URL is configured. It is not in the
// public allowlist, so the auth middleware requires a valid JWT.
func (h *MeOrderHandler) RegisterRoutes(mux *http.ServeMux) {
	if h.baseURL == "" {
		return
	}
	mux.HandleFunc("GET /api/me/orders/{id}", h.Get)
	mux.HandleFunc("POST /api/me/orders/{id}/cancel", h.Cancel)
}

// Get answers GET /api/me/orders/{id} with the order, or 404 when it is missing or not the caller's.
func (h *MeOrderHandler) Get(w http.ResponseWriter, r *http.Request) {
	// uuid.Parse also accepts 32-hex, braced and urn:uuid forms: forward only the canonical form.
	parsed, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeBadRequest(w, "id must be a UUID")
		return
	}
	id := parsed.String()
	customerID, found, ok := h.me.resolveCallerCustomerID(w, r)
	if !ok {
		return
	}
	if !found {
		h.spendLookupOnNoCustomer(r.Context(), id)
		writeOrderNotFound(w)
		return
	}
	body, status, err := h.fetch(r.Context(), id)
	if err != nil {
		writeOrderUpstreamFailure(w, err)
		return
	}
	switch status {
	case http.StatusOK:
		if !orderOwnedBy(body, customerID) {
			writeOrderNotFound(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	case http.StatusNotFound:
		writeOrderNotFound(w)
	default:
		writeOrderUpstreamFailure(w, errors.New("order management answered "+http.StatusText(status)))
	}
}

// spendLookupOnNoCustomer does the order lookup a caller with a customer would cost, and throws the
// answer away, so that "you have no customer" answers as slowly as "that order is not yours" (an
// unknown or foreign order reads the order first). Without it the 404s differ in time by the one
// upstream read: a difference that says whether an account exists, not anything about an order id.
// The outcome (an error included) is ignored: the caller gets the same 404 either way.
func (h *MeOrderHandler) spendLookupOnNoCustomer(ctx context.Context, id string) {
	_, _, _ = h.fetch(ctx, id)
}

// fetch GETs one order from Order Management and returns its body and status.
func (h *MeOrderHandler) fetch(ctx context.Context, id string) ([]byte, int, error) {
	ctx, cancel := context.WithTimeout(ctx, orderReadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.baseURL+productOrderPath+"/"+url.PathEscape(id), nil)
	if err != nil {
		return nil, 0, err
	}
	if err := setBearer(ctx, req, h.tokens); err != nil {
		return nil, 0, err
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOrderBody))
	return body, resp.StatusCode, err
}

// orderOwnedBy reports whether the order's customer relatedParty is customerID. An order that
// cannot be parsed or has no customer is nobody's.
func orderOwnedBy(order []byte, customerID string) bool {
	var o struct {
		RelatedParty []struct {
			ID   string `json:"id"`
			Role string `json:"role"`
		} `json:"relatedParty"`
	}
	if json.Unmarshal(order, &o) != nil {
		return false
	}
	for _, p := range o.RelatedParty {
		if p.Role == customerRole && p.ID == customerID {
			return true
		}
	}
	return false
}

func writeOrderNotFound(w http.ResponseWriter) {
	writeJSON(w, http.StatusNotFound, rpcFailureBody{Error: "Order not found", CorrelationID: uuid.New().String()})
}

func writeOrderUpstreamFailure(w http.ResponseWriter, err error) {
	id := uuid.New().String()
	slog.Error("order management request failed", "correlation_id", id, "error", err)
	writeJSON(w, http.StatusBadGateway, rpcFailureBody{Error: "Failed to read the order. Reference: " + id, CorrelationID: id})
}
