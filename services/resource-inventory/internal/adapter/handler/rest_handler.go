package handler

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"tmf/pkg/apiauth"
	"tmf/services/resource-inventory/internal/core/domain"
	"tmf/services/resource-inventory/internal/core/ports"
)

const (
	// BasePath is the TMF639 Resource collection.
	BasePath = "/tmf-api/resourceInventoryManagement/v4/resource"

	// The query parameters that narrow the list.
	StateFilter         = "lifecycleState"
	SpecificationFilter = "resourceSpecification.id"
	NameFilter          = "name"
	ExternalIDFilter    = "externalId"

	defaultLimit = 100
	maxLimit     = 500
)

// ScopeResourceReadAny is the scope the API needs (docs/architecture/API_AUTH.md). It is an
// operator's (or a calling service's): the inventory holds the network's ports, VLAN ids and ONTs,
// which belong to no customer, so there is no customer variant.
const ScopeResourceReadAny = "resource:read:any"

// RestHandler serves the read side of the TMF639 Resource resource. Resources are created by the
// completion of a resource order and retired by its cancellation (evt.resource.order.*), never
// through this API.
//
// Every request needs a valid bearer token (a 401 otherwise, also for an unknown path) and the
// ScopeResourceReadAny scope (a 403 otherwise, before the query string or the id is read).
type RestHandler struct {
	uc   ports.ResourceUseCase
	auth apiauth.Authenticator
}

// NewRestHandler returns a RestHandler over uc that accepts the tokens auth accepts.
func NewRestHandler(uc ports.ResourceUseCase, auth apiauth.Authenticator) *RestHandler {
	return &RestHandler{uc: uc, auth: auth}
}

// Register mounts the routes (the collection, one resource) and a JSON 404 for every other path on
// mux, each behind the token check, so no path is reachable without a token.
func (h *RestHandler) Register(mux *http.ServeMux) {
	h.route(mux, "GET "+BasePath, h.list)
	h.route(mux, "GET "+BasePath+"/{id}", h.get)
	h.route(mux, "/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	})
}

func (h *RestHandler) route(mux *http.ServeMux, pattern string, fn http.HandlerFunc) {
	mux.Handle(pattern, apiauth.Middleware(h.auth)(fn))
}

// allowed reports whether the caller holds the read scope; when it does not, a 403 naming the
// scope was written.
func allowed(w http.ResponseWriter, r *http.Request) bool {
	p, _ := apiauth.PrincipalFrom(r.Context())
	if p.HasScope(ScopeResourceReadAny) {
		return true
	}
	w.Header().Set("WWW-Authenticate", `Bearer realm="tmf-api", error="insufficient_scope", scope="`+ScopeResourceReadAny+`"`)
	writeError(w, http.StatusForbidden, "forbidden", "the token does not allow this: it needs the "+ScopeResourceReadAny+" scope")
	return false
}

// resource is the TMF639 representation of an inventory resource. lifecycleState, externalId and
// resourceOrder are extensions: the first is the authoritative state (resourceStatus and
// usageState are derived from it), the others say which order holds the resource.
type resource struct {
	ID                     string           `json:"id"`
	Href                   string           `json:"href"`
	Name                   string           `json:"name"`
	LifecycleState         string           `json:"lifecycleState"`
	ResourceStatus         string           `json:"resourceStatus"`
	UsageState             string           `json:"usageState"`
	StartOperatingDate     time.Time        `json:"startOperatingDate"`
	EndOperatingDate       *time.Time       `json:"endOperatingDate,omitempty"`
	ResourceSpecification  *ref             `json:"resourceSpecification,omitempty"`
	ResourceCharacteristic []characteristic `json:"resourceCharacteristic"`
	ResourceOrder          orderItem        `json:"resourceOrder"`
	Type                   string           `json:"@type"`
}

type ref struct {
	ID string `json:"id"`
}

type characteristic struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type orderItem struct {
	ID         string `json:"id"`
	ItemID     string `json:"itemId"`
	ExternalID string `json:"externalId,omitempty"`
}

func fromDomain(r domain.Resource) resource {
	out := resource{
		ID: r.ID, Href: BasePath + "/" + r.ID, Name: r.Name, LifecycleState: r.State,
		ResourceStatus: domain.ResourceStatus(r.State), UsageState: domain.UsageState(r.State),
		StartOperatingDate: r.CreatedAt, EndOperatingDate: r.RetiredAt,
		ResourceCharacteristic: []characteristic{{Name: "poolResourceId", Value: r.PoolResourceID}},
		ResourceOrder:          orderItem{ID: r.ResourceOrderID, ItemID: r.ResourceOrderItemID, ExternalID: r.ExternalID},
		Type:                   "Resource",
	}
	if r.SpecificationID != "" {
		out.ResourceSpecification = &ref{ID: r.SpecificationID}
	}
	return out
}

// filterOf reads the filters. A present parameter must be non-empty (and lifecycleState one of the
// states): a typo is a 400, not an empty list that looks like "nothing is installed", and an empty
// value is never read as "no filter". The returned message names the offending parameter.
func filterOf(r *http.Request) (f domain.Filter, problem string) {
	q := r.URL.Query()
	for _, p := range []struct {
		name string
		into *string
	}{{StateFilter, &f.State}, {SpecificationFilter, &f.SpecificationID}, {NameFilter, &f.Name}, {ExternalIDFilter, &f.ExternalID}} {
		if !q.Has(p.name) {
			continue
		}
		if *p.into = q.Get(p.name); *p.into == "" {
			return domain.Filter{}, p.name + " must not be empty"
		}
	}
	if q.Has(StateFilter) && !domain.ValidState(f.State) {
		return domain.Filter{}, StateFilter + " must be one of reserved, installed, inService, retired"
	}
	return f, ""
}

func (h *RestHandler) get(w http.ResponseWriter, r *http.Request) {
	if !allowed(w, r) {
		return
	}
	res, err := h.uc.GetResource(r.Context(), r.PathValue("id"))
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromDomain(res))
}

func (h *RestHandler) list(w http.ResponseWriter, r *http.Request) {
	if !allowed(w, r) {
		return
	}
	q := r.URL.Query()
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", "offset must be >= 0 and limit between 1 and "+strconv.Itoa(maxLimit))
		return
	}
	f, problem := filterOf(r)
	if problem != "" {
		writeError(w, http.StatusBadRequest, "badRequest", problem)
		return
	}
	resources, total, err := h.uc.ListResources(r.Context(), f, offset, limit)
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]resource, len(resources))
	for i, res := range resources {
		out[i] = fromDomain(res)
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
		writeError(w, http.StatusNotFound, "notFound", "resource not found")
		return
	}
	slog.Error("resource request failed", "error", err)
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
