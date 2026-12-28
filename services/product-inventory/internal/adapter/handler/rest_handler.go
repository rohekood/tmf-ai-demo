package handler

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"tmf/pkg/apiauth"
	"tmf/services/product-inventory/internal/core/domain"
	"tmf/services/product-inventory/internal/core/ports"
)

const (
	// BasePath is the TMF637 Product collection.
	BasePath = "/tmf-api/productInventory/v4/product"

	// CustomerFilter is the TMF query parameter that lists one customer's products.
	CustomerFilter = "relatedParty.id"

	defaultLimit = 100
	maxLimit     = 500
)

// The scopes the API checks (docs/architecture/API_AUTH.md). A customer token carries the plain
// scope and the customer claim and reaches its own products only; the ...:any scope is the
// operator's (and the service credentials of the BFF and Recommendation) and reaches every product.
const (
	ScopeRead    = "product:read"
	ScopeReadAny = "product:read:any"
)

// RestHandler serves the read side of the TMF637 Product resource. Products are created by the
// completion of an order (evt.order.management.completed), never through this API.
//
// Every request needs a valid bearer token (apiauth.Middleware, a 401 otherwise, also for an
// unknown path) and a read scope (403 otherwise). A customer token reaches its own products only:
// another customer's product answers the same 404 as an unknown id, so the API does not reveal
// which product ids exist.
type RestHandler struct {
	uc   ports.ProductUseCase
	auth apiauth.Authenticator
}

// NewRestHandler returns a RestHandler over uc that accepts the tokens auth accepts.
func NewRestHandler(uc ports.ProductUseCase, auth apiauth.Authenticator) *RestHandler {
	return &RestHandler{uc: uc, auth: auth}
}

// Handler returns the routes: the collection, one product, and a JSON 404 for everything else,
// all behind the token check.
func (h *RestHandler) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+BasePath, h.list)
	mux.HandleFunc("GET "+BasePath+"/{id}", h.get)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	})
	return apiauth.Middleware(h.auth)(mux)
}

// product is the TMF637 representation of a product.
type product struct {
	ID           string    `json:"id"`
	Href         string    `json:"href"`
	Status       string    `json:"status"`
	CreationDate time.Time `json:"creationDate"`
	// TerminationDate is when the product ended; absent unless its status is terminated.
	TerminationDate *time.Time       `json:"terminationDate,omitempty"`
	ProductOffering *ref             `json:"productOffering,omitempty"`
	Party           []relatedParty   `json:"relatedParty,omitempty"`
	OrderItem       []orderItem      `json:"productOrderItem"`
	Characteristic  []characteristic `json:"productCharacteristic"`
	Type            string           `json:"@type"`
}

type ref struct {
	ID string `json:"id"`
}

type relatedParty struct {
	ID   string `json:"id"`
	Role string `json:"role"`
}

type orderItem struct {
	OrderID     string `json:"productOrderId"`
	OrderItemID string `json:"orderItemId"`
}

type characteristic struct {
	Name  string `json:"name"`
	Value int    `json:"value"`
}

func fromDomain(p domain.Product) product {
	out := product{
		ID: p.ID, Href: BasePath + "/" + p.ID, Status: p.Status, CreationDate: p.CreatedAt,
		OrderItem:      []orderItem{{OrderID: p.OrderID, OrderItemID: p.OrderItemID}},
		Characteristic: []characteristic{{Name: "quantity", Value: p.Quantity}},
		Type:           "Product", TerminationDate: p.TerminationDate,
	}
	if p.OfferingID != "" {
		out.ProductOffering = &ref{ID: p.OfferingID}
	}
	if p.CustomerID != "" {
		out.Party = []relatedParty{{ID: p.CustomerID, Role: "customer"}}
	}
	return out
}

// customerScope reads the relatedParty.id filter. scoped is true when the parameter is present;
// a present but empty value is refused (ok false) rather than read as "every customer", so a
// caller that failed to resolve its customer id can never list everyone's products.
func customerScope(r *http.Request) (customerID string, scoped, ok bool) {
	q := r.URL.Query()
	if !q.Has(CustomerFilter) {
		return "", false, true
	}
	customerID = q.Get(CustomerFilter)
	return customerID, true, customerID != ""
}

// reach is what the caller's token lets it read. all is true for an operator (every product);
// otherwise the caller is a customer and owner is the customer id its products are limited to.
type reach struct {
	all   bool
	owner string
}

// owns reports whether the caller may read a product of customerID (a customer caller always has
// an owner, so a product without a customer is nobody's).
func (r reach) owns(customerID string) bool { return r.all || customerID == r.owner }

// access decides what the caller may read. ok is false when it lacks the scope (a 403 was
// written), also for a customer token that carries no customer, which owns nothing.
func access(w http.ResponseWriter, r *http.Request) (reach, bool) {
	p, _ := apiauth.PrincipalFrom(r.Context())
	if p.HasScope(ScopeReadAny) {
		return reach{all: true}, true
	}
	if !p.HasScope(ScopeRead) || p.CustomerID == "" {
		forbidden(w, "the token does not allow this: it needs the "+ScopeRead+" scope and a customer")
		return reach{}, false
	}
	return reach{owner: p.CustomerID}, true
}

func forbidden(w http.ResponseWriter, reason string) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="tmf-api", error="insufficient_scope", scope="`+ScopeRead+`"`)
	writeError(w, http.StatusForbidden, "forbidden", reason)
}

func (h *RestHandler) get(w http.ResponseWriter, r *http.Request) {
	rc, ok := access(w, r)
	if !ok {
		return
	}
	customerID, scoped, ok := customerScope(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", CustomerFilter+" must not be empty")
		return
	}
	p, err := h.uc.GetProduct(r.Context(), r.PathValue("id"))
	if err == nil && (!rc.owns(p.CustomerID) || (scoped && p.CustomerID != customerID)) {
		// Another customer's product is indistinguishable from a missing one.
		err = domain.ErrNotFound
	}
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromDomain(p))
}

func (h *RestHandler) list(w http.ResponseWriter, r *http.Request) {
	rc, ok := access(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", "offset must be >= 0 and limit between 1 and "+strconv.Itoa(maxLimit))
		return
	}
	customerID, scoped, ok := customerScope(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", CustomerFilter+" must not be empty")
		return
	}
	if !rc.all {
		// A customer lists its own products: the filter is implied, and naming another customer
		// is refused rather than answered with an empty page.
		if scoped && customerID != rc.owner {
			forbidden(w, "a customer lists its own products only")
			return
		}
		customerID = rc.owner
	}
	products, total, err := h.uc.ListProducts(r.Context(), customerID, offset, limit)
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]product, len(products))
	for i, p := range products {
		out[i] = fromDomain(p)
	}
	// TMF convention: X-Total-Count is every match, X-Result-Count the size of this page.
	w.Header().Set("X-Total-Count", strconv.Itoa(total))
	w.Header().Set("X-Result-Count", strconv.Itoa(len(out)))
	writeJSON(w, http.StatusOK, out)
}

// paging parses offset (default 0) and limit (default defaultLimit); ok is false for a value that
// is not an integer in range.
func paging(offsetStr, limitStr string) (offset, limit int, ok bool) {
	offset, limit = 0, defaultLimit
	if offsetStr != "" {
		n, err := strconv.Atoi(offsetStr)
		if err != nil || n < 0 {
			return 0, 0, false
		}
		offset = n
	}
	if limitStr != "" {
		n, err := strconv.Atoi(limitStr)
		if err != nil || n < 1 || n > maxLimit {
			return 0, 0, false
		}
		limit = n
	}
	return offset, limit, true
}

func writeFailure(w http.ResponseWriter, err error) {
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "notFound", "product not found")
		return
	}
	slog.Error("product request failed", "error", err)
	writeError(w, http.StatusInternalServerError, "internalError", "internal error")
}

func writeError(w http.ResponseWriter, status int, code, reason string) {
	writeJSON(w, status, map[string]string{"code": code, "reason": reason})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		slog.Error("failed to encode response", "error", err)
	}
}
