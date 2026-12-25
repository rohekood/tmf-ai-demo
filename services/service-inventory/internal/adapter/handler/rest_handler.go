package handler

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"tmf/services/service-inventory/internal/core/domain"
	"tmf/services/service-inventory/internal/core/ports"
)

const (
	// BasePath is the TMF638 Service collection.
	BasePath = "/tmf-api/serviceInventory/v4/service"

	// CustomerFilter is the TMF query parameter that lists one customer's services.
	CustomerFilter = "relatedParty.id"

	// StateFilter is the TMF query parameter that lists the services in one state.
	StateFilter = "state"

	defaultLimit = 100
	maxLimit     = 500
)

// RestHandler serves the read side of the TMF638 Service resource. Services are created by the
// completion of a service order (evt.service.order.state.changed), never through this API.
type RestHandler struct{ uc ports.ServiceUseCase }

// NewRestHandler returns a RestHandler over uc.
func NewRestHandler(uc ports.ServiceUseCase) *RestHandler { return &RestHandler{uc: uc} }

// Handler returns the routes: the collection, one service, and a JSON 404 for everything else.
func (h *RestHandler) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+BasePath, h.list)
	mux.HandleFunc("GET "+BasePath+"/{id}", h.get)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	})
	return mux
}

// service is the TMF638 representation of a service.
type service struct {
	ID                   string         `json:"id"`
	Href                 string         `json:"href"`
	State                string         `json:"state"`
	StartDate            time.Time      `json:"startDate"`
	ServiceSpecification *ref           `json:"serviceSpecification,omitempty"`
	Party                []relatedParty `json:"relatedParty,omitempty"`
	ServiceOrderItem     []orderItem    `json:"serviceOrderItem"`
	Type                 string         `json:"@type"`
}

type ref struct {
	ID string `json:"id"`
}

type relatedParty struct {
	ID   string `json:"id"`
	Role string `json:"role"`
}

type orderItem struct {
	ServiceOrderID string `json:"serviceOrderId"`
	ItemID         string `json:"itemId"`
	ItemAction     string `json:"itemAction"`
}

func fromDomain(s domain.Service) service {
	out := service{
		ID: s.ID, Href: BasePath + "/" + s.ID, State: s.State, StartDate: s.CreatedAt,
		ServiceOrderItem: []orderItem{{ServiceOrderID: s.ServiceOrderID, ItemID: s.ServiceOrderItemID, ItemAction: domain.ActionAdd}},
		Type:             "Service",
	}
	if s.SpecificationID != "" {
		out.ServiceSpecification = &ref{ID: s.SpecificationID}
	}
	if s.CustomerID != "" {
		out.Party = []relatedParty{{ID: s.CustomerID, Role: "customer"}}
	}
	return out
}

// customerScope reads the relatedParty.id filter. scoped is true when the parameter is present;
// a present but empty value is refused (ok false) rather than read as "every customer", so a
// caller that failed to resolve its customer id can never list everyone's services.
func customerScope(r *http.Request) (customerID string, scoped, ok bool) {
	q := r.URL.Query()
	if !q.Has(CustomerFilter) {
		return "", false, true
	}
	customerID = q.Get(CustomerFilter)
	return customerID, true, customerID != ""
}

// stateScope reads the state filter. A present value must be a TMF638 state (ok false otherwise,
// an empty one included): a typo is a 400, not an empty list that looks like "no services".
func stateScope(r *http.Request) (state string, ok bool) {
	q := r.URL.Query()
	if !q.Has(StateFilter) {
		return "", true
	}
	state = q.Get(StateFilter)
	return state, domain.ValidState(state)
}

func (h *RestHandler) get(w http.ResponseWriter, r *http.Request) {
	customerID, scoped, ok := customerScope(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", CustomerFilter+" must not be empty")
		return
	}
	s, err := h.uc.GetService(r.Context(), r.PathValue("id"))
	if err == nil && scoped && s.CustomerID != customerID {
		// Another customer's service is indistinguishable from a missing one.
		err = domain.ErrNotFound
	}
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromDomain(s))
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
	state, ok := stateScope(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", StateFilter+" must be a TMF638 service state")
		return
	}
	services, total, err := h.uc.ListServices(r.Context(), domain.Filter{CustomerID: customerID, State: state}, offset, limit)
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]service, len(services))
	for i, s := range services {
		out[i] = fromDomain(s)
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
		writeError(w, http.StatusNotFound, "notFound", "service not found")
		return
	}
	slog.Error("service request failed", "error", err)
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
