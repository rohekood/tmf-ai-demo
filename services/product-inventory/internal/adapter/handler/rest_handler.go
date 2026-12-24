package handler

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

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

// RestHandler serves the read side of the TMF637 Product resource. Products are created by the
// completion of an order (evt.order.management.completed), never through this API.
type RestHandler struct{ uc ports.ProductUseCase }

// NewRestHandler returns a RestHandler over uc.
func NewRestHandler(uc ports.ProductUseCase) *RestHandler { return &RestHandler{uc: uc} }

// Handler returns the routes: the collection, one product, and a JSON 404 for everything else.
func (h *RestHandler) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+BasePath, h.list)
	mux.HandleFunc("GET "+BasePath+"/{id}", h.get)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	})
	return mux
}

// product is the TMF637 representation of a product.
type product struct {
	ID              string           `json:"id"`
	Href            string           `json:"href"`
	Status          string           `json:"status"`
	CreationDate    time.Time        `json:"creationDate"`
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
		Type:           "Product",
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

func (h *RestHandler) get(w http.ResponseWriter, r *http.Request) {
	customerID, scoped, ok := customerScope(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", CustomerFilter+" must not be empty")
		return
	}
	p, err := h.uc.GetProduct(r.Context(), r.PathValue("id"))
	if err == nil && scoped && p.CustomerID != customerID {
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
	q := r.URL.Query()
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", "offset must be >= 0 and limit between 1 and "+strconv.Itoa(maxLimit))
		return
	}
	customerID, _, ok := customerScope(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", CustomerFilter+" must not be empty")
		return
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
