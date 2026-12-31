package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"tmf/pkg/apiauth"
	"tmf/pkg/rabbitmq"
	"tmf/services/order-management/internal/core/domain"
	"tmf/services/order-management/internal/core/ports"
)

const (
	// BasePath is the TMF622 ProductOrder collection.
	BasePath = "/tmf-api/productOrderingManagement/v4/productOrder"
	// CancelPath is the TMF622 CancelProductOrder collection: a POST asks for a cancel.
	CancelPath = "/tmf-api/productOrderingManagement/v4/cancelProductOrder"

	// maxBody caps the cancel request body.
	maxBody = 1 << 20

	defaultLimit = 100
	maxLimit     = 500
)

// The scopes the API checks (docs/architecture/API_AUTH.md). A customer token carries the plain
// scope and the customer claim and reaches its own orders only; the ...:any scope is the
// operator's (and the BFF's service credential) and reaches every order.
const (
	ScopeRead      = "order:read"
	ScopeReadAny   = "order:read:any"
	ScopeCancel    = "order:cancel"
	ScopeCancelAny = "order:cancel:any"
	// ScopeCreate lets a customer end their own products (TMF622 items with action delete);
	// ScopeCreateAny lets an operator end any customer's.
	ScopeCreate    = "order:create"
	ScopeCreateAny = "order:create:any"
)

// RestHandler serves the read side of the TMF622 ProductOrder resource and its cancel
// (CancelProductOrder). Orders are created by the checkout saga (cmd.order.management.create),
// never through this API.
//
// Every request needs a valid bearer token (apiauth.Middleware, a 401 otherwise, also for an
// unknown path) and the scope of the operation (403 otherwise). A customer token reaches its own
// orders only: another customer's order answers the same 404 as an unknown id, so the API does not
// reveal which order ids exist.
type RestHandler struct {
	uc   ports.OrderUseCase
	auth apiauth.Authenticator
}

// NewRestHandler returns a RestHandler over uc that accepts the tokens auth accepts.
func NewRestHandler(uc ports.OrderUseCase, auth apiauth.Authenticator) *RestHandler {
	return &RestHandler{uc: uc, auth: auth}
}

// Handler returns the routes: the collection, one order, the cancel and a JSON 404 for everything
// else, all behind the token check.
func (h *RestHandler) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+BasePath, h.list)
	mux.HandleFunc("GET "+BasePath+"/{id}", h.get)
	mux.HandleFunc("POST "+BasePath, h.create)
	mux.HandleFunc("POST "+CancelPath, h.cancel)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	})
	return apiauth.Middleware(h.auth)(identity(mux))
}

// identity carries the authenticated caller (the token's subject, never a header the caller sent)
// and the caller's X-Correlation-ID into the request context, where the repository takes them for
// the audit trigger and the outbox row's headers (the same keys the RabbitMQ consumer sets).
func identity(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if p, _ := apiauth.PrincipalFrom(ctx); p.Subject != "" {
			ctx = context.WithValue(ctx, rabbitmq.ContextKeyUserID, p.Subject)
		}
		if corr := r.Header.Get(rabbitmq.HeaderCorrelationID); corr != "" {
			ctx = context.WithValue(ctx, rabbitmq.ContextKeyCorrelationID, corr)
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// cancelProductOrderCreate is the TMF622 CancelProductOrder_Create body.
type cancelProductOrderCreate struct {
	ProductOrder *struct {
		ID string `json:"id"`
	} `json:"productOrder"`
	CancellationReason        string     `json:"cancellationReason"`
	RequestedCancellationDate *time.Time `json:"requestedCancellationDate"`
}

// cancelProductOrder is the TMF622 CancelProductOrder answer. The cancel is applied before the
// answer (synchronously), so its state is done; it is not stored, so it has no href to read it by.
type cancelProductOrder struct {
	ID                        string     `json:"id"`
	State                     string     `json:"state"`
	CancellationReason        string     `json:"cancellationReason,omitempty"`
	RequestedCancellationDate *time.Time `json:"requestedCancellationDate,omitempty"`
	ProductOrder              orderRef   `json:"productOrder"`
	Type                      string     `json:"@type"`
}

type orderRef struct {
	ID   string `json:"id"`
	Href string `json:"href"`
}

// access decides who may use an operation: any is the operator scope, own the customer scope.
// all is true for an operator; otherwise the caller is a customer and owns reports whether an
// order is theirs. ok is false when the caller lacks the scope (a 403 was written), also for a
// customer token that carries no customer, which owns nothing.
func access(w http.ResponseWriter, r *http.Request, anyScope, ownScope string) (all bool, owns func(domain.ProductOrder) bool, ok bool) {
	p, _ := apiauth.PrincipalFrom(r.Context())
	if p.HasScope(anyScope) {
		return true, nil, true
	}
	if !p.HasScope(ownScope) || p.CustomerID == "" {
		w.Header().Set("WWW-Authenticate", `Bearer realm="tmf-api", error="insufficient_scope", scope="`+ownScope+`"`)
		writeError(w, http.StatusForbidden, "forbidden", "the token does not allow this: it needs the "+ownScope+" scope and a customer")
		return false, nil, false
	}
	return false, func(o domain.ProductOrder) bool { return o.CustomerID == p.CustomerID }, true
}

func writeOrderNotFound(w http.ResponseWriter) {
	writeError(w, http.StatusNotFound, "notFound", "order not found")
}

func (h *RestHandler) cancel(w http.ResponseWriter, r *http.Request) {
	all, owns, ok := access(w, r, ScopeCancelAny, ScopeCancel)
	if !ok {
		return
	}
	var in cancelProductOrderCreate
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "badRequest", "the body must be a CancelProductOrder JSON object")
		return
	}
	if in.ProductOrder == nil || in.ProductOrder.ID == "" {
		writeError(w, http.StatusBadRequest, "badRequest", "productOrder.id is required")
		return
	}
	if !all {
		// A customer cancels its own orders only. The lookup is the ownership check: an order that
		// is another customer's answers like an unknown one and is never cancelled.
		o, err := h.uc.GetOrder(r.Context(), in.ProductOrder.ID)
		if err != nil {
			writeFailure(w, err)
			return
		}
		if !owns(o) {
			writeOrderNotFound(w)
			return
		}
	}
	if _, err := h.uc.RequestCancel(r.Context(), domain.CancelRequest{OrderID: in.ProductOrder.ID, Reason: in.CancellationReason}); err != nil {
		writeFailure(w, err)
		return
	}
	id := in.ProductOrder.ID
	writeJSON(w, http.StatusCreated, cancelProductOrder{
		ID: uuid.NewString(), State: "done", CancellationReason: in.CancellationReason,
		RequestedCancellationDate: in.RequestedCancellationDate,
		ProductOrder:              orderRef{ID: id, Href: BasePath + "/" + id}, Type: "CancelProductOrder",
	})
}

// productOrderCreate is the TMF622 ProductOrder_Create body of a termination: items with action
// delete, each naming the product it ends. relatedParty is accepted and ignored: the customer is the
// token's (or, for an operator, the products' owner).
type productOrderCreate struct {
	Items []struct {
		ID      string `json:"id"`
		Action  string `json:"action"`
		Product *struct {
			ID string `json:"id"`
		} `json:"product"`
	} `json:"productOrderItem"`
	Notes []struct {
		Text string `json:"text"`
	} `json:"note"`
}

// create is POST .../productOrder: the only order that can be placed over the API is a termination
// (every item has action delete and names a product the caller owns); purchases come from the checkout.
func (h *RestHandler) create(w http.ResponseWriter, r *http.Request) {
	all, _, ok := access(w, r, ScopeCreateAny, ScopeCreate)
	if !ok {
		return
	}
	var in productOrderCreate
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "badRequest", "the body must be a ProductOrder JSON object")
		return
	}
	req := domain.TerminationRequest{}
	for _, it := range in.Items {
		if it.Action != domain.ActionDelete || it.Product == nil || it.Product.ID == "" {
			writeError(w, http.StatusBadRequest, "badRequest",
				"every productOrderItem needs action \"delete\" and a product.id: only a termination can be ordered over the API")
			return
		}
		req.ProductIDs = append(req.ProductIDs, it.Product.ID)
	}
	if len(in.Notes) > 0 {
		req.Note = in.Notes[0].Text
	}
	if !all {
		p, _ := apiauth.PrincipalFrom(r.Context())
		req.OwnerID = p.CustomerID
	}
	order, err := h.uc.TerminateProducts(r.Context(), req)
	if err != nil {
		writeFailure(w, err)
		return
	}
	w.Header().Set("Location", BasePath+"/"+order.ID)
	writeJSON(w, http.StatusCreated, fromDomain(order))
}

// productOrder is the TMF622 representation of an order.
type productOrder struct {
	ID         string          `json:"id"`
	Href       string          `json:"href"`
	ExternalID string          `json:"externalId"` // the checkout saga that created the order
	State      string          `json:"state"`
	OrderDate  time.Time       `json:"orderDate"`
	CartID     string          `json:"cartId,omitempty"`
	Party      []relatedParty  `json:"relatedParty,omitempty"`
	Items      json.RawMessage `json:"productOrderItem,omitempty"`
	// TotalPrice is the cart's total price list: the recurring total first, then the oneTime one
	// when the cart has a fee; absent for an order stored without one (docs/interfaces/order-management.json).
	TotalPrice []json.RawMessage `json:"orderTotalPrice,omitempty"`
	Notes      []note            `json:"note,omitempty"`
	// Fulfilment is the state of the order's service order (Service Ordering), recorded beside the
	// order's own state; absent until the first report.
	Fulfilment *fulfilment `json:"fulfilment,omitempty"`
	// Installation is the field visit that completed the order's installation; absent until reported.
	Installation *installation `json:"installation,omitempty"`
	Type         string        `json:"@type"`
}

// note is a TMF622 Note: why a held order is held.
type note struct {
	Author string `json:"author"`
	Text   string `json:"text"`
}

// fulfilment is the product order's fulfilment: the service order's state and, for a failed one,
// the fallout flag (recorded only; handled by gap-025-assurance-sla-and-fallout).
type fulfilment struct {
	ServiceOrderID string `json:"serviceOrderId"`
	State          string `json:"state"`
	Reason         string `json:"reason,omitempty"`
	// NothingToFulfil: the service order has nothing that will be fulfilled, so the product can be
	// terminated without waiting for a final state.
	NothingToFulfil bool      `json:"nothingToFulfil,omitempty"`
	Fallout         bool      `json:"fallout"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

// installation is the product order's installation: the completed work order.
type installation struct {
	WorkOrderID string    `json:"workOrderId"`
	CompletedAt time.Time `json:"completedAt"`
}

type relatedParty struct {
	ID   string `json:"id"`
	Role string `json:"role"`
}

func fromDomain(o domain.ProductOrder) productOrder {
	out := productOrder{
		ID: o.ID, Href: BasePath + "/" + o.ID, ExternalID: o.SagaID, State: o.State,
		OrderDate: o.CreatedAt, CartID: o.CartID, Type: "ProductOrder",
	}
	if o.CustomerID != "" {
		out.Party = []relatedParty{{ID: o.CustomerID, Role: "customer"}}
	}
	// The command was parsed as a JSON object when it was accepted, so this cannot fail on a
	// stored cart; an order stored without items simply has none.
	var cart struct {
		Items          json.RawMessage   `json:"items"`
		CartTotalPrice []json.RawMessage `json:"cartTotalPrice"`
		CreditReferral struct {
			Reasons []string `json:"reasons"`
		} `json:"creditReferral"`
	}
	_ = json.Unmarshal(o.Cart, &cart)
	out.Items = cart.Items
	// The order's total price list is the cart's cartTotalPrice as stored (recurring first, then a oneTime
	// fee when there is one); an order stored before cartTotalPrice existed has none to show.
	out.TotalPrice = cart.CartTotalPrice
	if o.State == domain.StateHeld {
		text := "Held for credit review"
		if len(cart.CreditReferral.Reasons) > 0 {
			text += ": " + strings.Join(cart.CreditReferral.Reasons, ", ")
		}
		out.Notes = []note{{Author: "credit-check", Text: text}}
	}
	if f := o.Fulfilment; f != nil {
		out.Fulfilment = &fulfilment{ServiceOrderID: f.ServiceOrderID, State: f.State, Reason: f.Reason, NothingToFulfil: f.NothingToFulfil, Fallout: f.Fallout(), UpdatedAt: f.At}
		if o.TerminationFailed() {
			text := "Termination failed: the product has ended in inventory and billing, but its service is still configured and its resources are kept; an operator must finish the take-down"
			if f.Reason != "" {
				text += " (" + f.Reason + ")"
			}
			out.Notes = append(out.Notes, note{Author: "service-ordering", Text: text})
		} else if f.Fallout() {
			text := "Fulfilment failed (fallout)"
			if f.Reason != "" {
				text += ": " + f.Reason
			}
			out.Notes = append(out.Notes, note{Author: "service-ordering", Text: text})
		}
	}
	if i := o.Installation; i != nil {
		out.Installation = &installation{WorkOrderID: i.WorkOrderID, CompletedAt: i.CompletedAt}
	}
	return out
}

func (h *RestHandler) get(w http.ResponseWriter, r *http.Request) {
	all, owns, ok := access(w, r, ScopeReadAny, ScopeRead)
	if !ok {
		return
	}
	o, err := h.uc.GetOrder(r.Context(), r.PathValue("id"))
	if err != nil {
		writeFailure(w, err)
		return
	}
	if !all && !owns(o) {
		writeOrderNotFound(w)
		return
	}
	writeJSON(w, http.StatusOK, fromDomain(o))
}

// list is the operator's: the collection spans every customer, and a customer reads its own orders
// one by one (the ids it got from checkout).
func (h *RestHandler) list(w http.ResponseWriter, r *http.Request) {
	if p, _ := apiauth.PrincipalFrom(r.Context()); !p.HasScope(ScopeReadAny) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="tmf-api", error="insufficient_scope", scope="`+ScopeReadAny+`"`)
		writeError(w, http.StatusForbidden, "forbidden", "listing orders needs the "+ScopeReadAny+" scope")
		return
	}
	q := r.URL.Query()
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", "offset must be >= 0 and limit between 1 and "+strconv.Itoa(maxLimit))
		return
	}
	filter := domain.OrderFilter{Kind: q.Get("kind"), Fulfilment: q.Get("fulfilmentState")}
	if b := q.Get("createdBefore"); b != "" {
		t, err := parseInstant(b)
		if err != nil {
			writeError(w, http.StatusBadRequest, "badRequest", "createdBefore must be an RFC 3339 date-time with a time zone (Z or an offset, a + written as %2B)")
			return
		}
		filter.Before = t
	}
	orders, err := h.uc.ListOrders(r.Context(), filter, offset, limit)
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]productOrder, len(orders))
	for i, o := range orders {
		out[i] = fromDomain(o)
	}
	w.Header().Set("X-Result-Count", strconv.Itoa(len(out)))
	writeJSON(w, http.StatusOK, out)
}

// parseInstant reads an RFC 3339 date-time (TMF630 REST design guidelines: date-times are ISO 8601,
// always with a time zone). A "+" offset that a client left unencoded in the URL arrives as a space
// ("...T10:00:00 01:00"); a space cannot occur in a valid value, so it is read as the "+" it was. A
// value without a time zone is refused: it would be read in the server's zone.
func parseInstant(v string) (time.Time, error) {
	return time.Parse(time.RFC3339, strings.ReplaceAll(v, " ", "+"))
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
		writeOrderNotFound(w)
		return
	}
	switch {
	case errors.Is(err, domain.ErrProductNotFound):
		writeError(w, http.StatusNotFound, "notFound", "product not found")
		return
	case errors.Is(err, domain.ErrNotCancellable), errors.Is(err, domain.ErrNotTerminable):
		writeError(w, http.StatusConflict, "conflict", err.Error())
		return
	case errors.Is(err, domain.ErrInvalidRequest):
		writeError(w, http.StatusBadRequest, "badRequest", err.Error())
		return
	case errors.Is(err, domain.ErrTerminationUnavailable):
		writeError(w, http.StatusNotImplemented, "notImplemented", err.Error())
		return
	case errors.Is(err, domain.ErrProductInventoryUnavailable):
		slog.Error("product inventory unavailable", "error", err)
		writeError(w, http.StatusBadGateway, "badGateway", "product inventory is unavailable, try again")
		return
	}
	slog.Error("order request failed", "error", err)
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
