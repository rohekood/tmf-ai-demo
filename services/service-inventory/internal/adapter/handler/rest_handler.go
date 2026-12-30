package handler

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"tmf/pkg/apiauth"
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

// The scopes the API checks (docs/architecture/API_AUTH.md). ScopeServiceRead is a customer's: it
// needs the customer claim and reaches the customer's own services only. ScopeServiceReadAny is an
// operator's (or a calling service's) and reaches every customer's.
const (
	ScopeServiceRead    = "service:read"
	ScopeServiceReadAny = "service:read:any"
)

// RestHandler serves the read side of the TMF638 Service resource. Services are created by the
// completion of a service order (evt.service.order.state.changed), never through this API.
//
// Every request needs a valid bearer token (a 401 otherwise, also for an unknown path) and a read
// scope (a 403 otherwise, before the query string or the id is read). A customer token reaches its
// own services only: another customer's service answers the same 404 as an unknown id, so the API
// does not reveal which ids exist.
type RestHandler struct {
	uc   ports.ServiceUseCase
	auth apiauth.Authenticator
}

// NewRestHandler returns a RestHandler over uc that accepts the tokens auth accepts.
func NewRestHandler(uc ports.ServiceUseCase, auth apiauth.Authenticator) *RestHandler {
	return &RestHandler{uc: uc, auth: auth}
}

// Register mounts the routes (the collection, one service), a 405 for any other verb on them, and a JSON 404 for every other path on
// mux, each behind the token check, so no path is reachable without a token.
func (h *RestHandler) Register(mux *http.ServeMux) {
	h.route(mux, "GET "+BasePath, h.list)
	h.route(mux, "GET "+BasePath+"/{id}", h.get)
	// The same paths for every other verb: 405 with Allow, behind the token check like the rest.
	h.route(mux, BasePath, methodNotAllowed)
	h.route(mux, BasePath+"/{id}", methodNotAllowed)
	h.route(mux, "/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	})
}

// methodNotAllowed answers a verb the read-only API does not route on a known path.
func methodNotAllowed(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Allow", http.MethodGet)
	writeError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "method not allowed: use GET")
}

func (h *RestHandler) route(mux *http.ServeMux, pattern string, fn http.HandlerFunc) {
	mux.Handle(pattern, apiauth.Middleware(h.auth)(fn))
}

// reach is what the caller's token lets it touch: every customer's services (an operator), or only
// owner's, the customer claim.
type reach struct {
	all   bool
	owner string
}

// owns reports whether the caller may touch a service of customerID.
func (r reach) owns(customerID string) bool { return r.all || customerID == r.owner }

// access decides what the caller may read. ok is false when the caller lacks the scope (a 403 was
// written), also for a customer token that carries no customer, which owns nothing.
func access(w http.ResponseWriter, r *http.Request) (reach, bool) {
	p, _ := apiauth.PrincipalFrom(r.Context())
	if p.HasScope(ScopeServiceReadAny) {
		return reach{all: true}, true
	}
	if p.HasScope(ScopeServiceRead) && p.CustomerID != "" {
		return reach{owner: p.CustomerID}, true
	}
	forbidden(w, ScopeServiceRead, "the token does not allow this: it needs the "+ScopeServiceRead+" scope and a customer, or "+ScopeServiceReadAny)
	return reach{}, false
}

// forbidden answers 403 with the scope that would have allowed the call.
func forbidden(w http.ResponseWriter, scope, message string) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="tmf-api", error="insufficient_scope", scope="`+scope+`"`)
	writeError(w, http.StatusForbidden, "forbidden", message)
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

// customerFilter resolves the customer a list is about. An operator may leave the filter out (every
// customer) or name one. A customer reads its own: the parameter may be left out or name it; naming
// another customer is a 403 (whether or not that customer has services). A present but empty value
// is a 400 for both, rather than read as "every customer".
func customerFilter(w http.ResponseWriter, q url.Values, rc reach) (string, bool) {
	value := q.Get(CustomerFilter)
	if q.Has(CustomerFilter) && value == "" {
		writeError(w, http.StatusBadRequest, "badRequest", CustomerFilter+" must not be empty")
		return "", false
	}
	if rc.all {
		return value, true
	}
	if value != "" && value != rc.owner {
		forbidden(w, ScopeServiceReadAny, "the token does not allow reading another customer's services")
		return "", false
	}
	return rc.owner, true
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
	rc, ok := access(w, r)
	if !ok {
		return
	}
	s, err := h.uc.GetService(r.Context(), r.PathValue("id"))
	if err == nil && !rc.owns(s.CustomerID) {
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
	rc, ok := access(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	customerID, ok := customerFilter(w, q, rc)
	if !ok {
		return
	}
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", "offset must be >= 0 and limit between 1 and "+strconv.Itoa(maxLimit))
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
