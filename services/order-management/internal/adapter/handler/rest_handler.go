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

// RestHandler serves the read side of the TMF622 ProductOrder resource and its cancel
// (CancelProductOrder). Orders are created by the checkout saga (cmd.order.management.create),
// never through this API.
type RestHandler struct{ uc ports.OrderUseCase }

// NewRestHandler returns a RestHandler over uc.
func NewRestHandler(uc ports.OrderUseCase) *RestHandler { return &RestHandler{uc: uc} }

// Handler returns the routes: the collection, one order, and a JSON 404 for everything else.
func (h *RestHandler) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+BasePath, h.list)
	mux.HandleFunc("GET "+BasePath+"/{id}", h.get)
	mux.HandleFunc("POST "+CancelPath, h.cancel)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	})
	return identity(mux)
}

// identity carries the caller's X-User-ID and X-Correlation-ID into the request context, where the
// repository takes them for the audit trigger and the outbox row's headers (the same keys the
// RabbitMQ consumer sets).
func identity(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if user := r.Header.Get(rabbitmq.HeaderUserID); user != "" {
			ctx = context.WithValue(ctx, rabbitmq.ContextKeyUserID, user)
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

func (h *RestHandler) cancel(w http.ResponseWriter, r *http.Request) {
	var in cancelProductOrderCreate
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "badRequest", "the body must be a CancelProductOrder JSON object")
		return
	}
	if in.ProductOrder == nil || in.ProductOrder.ID == "" {
		writeError(w, http.StatusBadRequest, "badRequest", "productOrder.id is required")
		return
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
	ServiceOrderID string    `json:"serviceOrderId"`
	State          string    `json:"state"`
	Reason         string    `json:"reason,omitempty"`
	Fallout        bool      `json:"fallout"`
	UpdatedAt      time.Time `json:"updatedAt"`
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
		out.Fulfilment = &fulfilment{ServiceOrderID: f.ServiceOrderID, State: f.State, Reason: f.Reason, Fallout: f.Fallout(), UpdatedAt: f.At}
		if f.Fallout() {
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
	o, err := h.uc.GetOrder(r.Context(), r.PathValue("id"))
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromDomain(o))
}

func (h *RestHandler) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", "offset must be >= 0 and limit between 1 and "+strconv.Itoa(maxLimit))
		return
	}
	orders, err := h.uc.ListOrders(r.Context(), offset, limit)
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
		writeError(w, http.StatusNotFound, "notFound", "order not found")
		return
	}
	if errors.Is(err, domain.ErrNotCancellable) {
		writeError(w, http.StatusConflict, "conflict", err.Error())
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
