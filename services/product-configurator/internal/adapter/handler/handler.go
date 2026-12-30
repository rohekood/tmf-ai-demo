// Package handler serves the Product Configurator's REST APIs: the policy repository (a TMF644
// style subset) and checkProductConfiguration (TMF C027, shaped like TMF760).
package handler

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"tmf/services/product-configurator/internal/core/domain"
	"tmf/services/product-configurator/internal/core/ports"
)

// API paths and limits.
const (
	// BasePath is the policy collection.
	BasePath = "/tmf-api/policyManagement/v4/policy"
	// CheckPath is the configuration check.
	CheckPath = "/tmf-api/productConfigurationManagement/v4/checkProductConfiguration"

	defaultLimit = 100
	maxLimit     = 500
	maxBody      = 1 << 20
)

// HTTP serves the REST APIs.
type HTTP struct {
	policies ports.Policies
	config   ports.Configurator
}

// NewHTTP wires the APIs to the use cases.
func NewHTTP(p ports.Policies, c ports.Configurator) *HTTP { return &HTTP{policies: p, config: c} }

// Register mounts the endpoints on mux.
func (h *HTTP) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET "+BasePath, h.list)
	mux.HandleFunc("POST "+BasePath, h.create)
	mux.HandleFunc("GET "+BasePath+"/{id}", h.get)
	mux.HandleFunc("PATCH "+BasePath+"/{id}", h.patch)
	mux.HandleFunc("DELETE "+BasePath+"/{id}", h.delete)
	mux.HandleFunc("POST "+CheckPath, h.check)
}

func itoa(n int) string { return strconv.Itoa(n) }

func (h *HTTP) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeError(w, http.StatusBadRequest, "offset must be >= 0 and limit between 1 and "+itoa(maxLimit))
		return
	}
	ps, err := h.policies.List(r.Context(), q.Get("lifecycleStatus"), offset, limit)
	if err != nil {
		writeFailure(w, r, err)
		return
	}
	out := make([]policy, len(ps))
	for i, p := range ps {
		out[i] = fromDomain(p)
	}
	w.Header().Set("X-Result-Count", itoa(len(out)))
	writeJSON(w, http.StatusOK, out)
}

func (h *HTTP) get(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	p, err := h.policies.Get(r.Context(), id)
	if err != nil {
		writeFailure(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, fromDomain(p))
}

func (h *HTTP) create(w http.ResponseWriter, r *http.Request) {
	var body policy
	if !decode(w, r, &body) {
		return
	}
	p, warnings, err := h.policies.Create(r.Context(), domain.Policy{
		Name: body.Name, Description: body.Description, Status: body.LifecycleStatus, Rules: rulesToDomain(body.PolicyRule),
	})
	if err != nil {
		writeFailure(w, r, err)
		return
	}
	w.Header().Set("Location", BasePath+"/"+p.ID)
	out := fromDomain(p)
	out.Warning = warnings
	writeJSON(w, http.StatusCreated, out)
}

func (h *HTTP) patch(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var body policyPatch
	if !decode(w, r, &body) {
		return
	}
	if body.Name == nil && body.Description == nil && body.LifecycleStatus == nil && body.PolicyRule == nil {
		writeError(w, http.StatusBadRequest, "the body must set name, description, lifecycleStatus or policyRule")
		return
	}
	patch := ports.PolicyPatch{Name: body.Name, Description: body.Description, Status: body.LifecycleStatus}
	if body.PolicyRule != nil {
		rules := rulesToDomain(*body.PolicyRule)
		patch.Rules = &rules
	}
	p, warnings, err := h.policies.Patch(r.Context(), id, patch)
	if err != nil {
		writeFailure(w, r, err)
		return
	}
	out := fromDomain(p)
	out.Warning = warnings
	writeJSON(w, http.StatusOK, out)
}

func (h *HTTP) delete(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := h.policies.Delete(r.Context(), id); err != nil {
		writeFailure(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// check answers 200 with the verdict whether the configuration is valid or not: the verdict is
// the resource. A malformed request is 400 and an unreadable catalog 502.
func (h *HTTP) check(w http.ResponseWriter, r *http.Request) {
	var req checkRequest
	if !decode(w, r, &req) {
		return
	}
	items := make([]domain.Item, len(req.ConfigurationItem))
	for i, it := range req.ConfigurationItem {
		items[i] = domain.Item{OfferingID: it.ProductOffering.ID, Quantity: 1}
		if it.Quantity != nil {
			items[i].Quantity = *it.Quantity
		}
	}
	vs, err := h.config.Check(r.Context(), items)
	if err != nil {
		writeFailure(w, r, err)
		return
	}
	out := checkResponse{Type: "CheckProductConfiguration", State: "valid", Violation: make([]violation, len(vs))}
	for i, v := range vs {
		out.Violation[i] = toViolation(v)
	}
	if len(vs) > 0 {
		out.State = "invalid"
	}
	slog.InfoContext(r.Context(), "configuration checked", "items", len(items), "state", out.State, "violations", len(vs))
	writeJSON(w, http.StatusOK, out)
}

// decode reads the JSON body into v; false means the 400 was written.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "request body is not valid JSON of the expected shape")
		return false
	}
	return true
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

// pathID returns the {id} path value when it can be a policy id; any other spelling names
// nothing and answers 404 before the use case.
func pathID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("id")
	if !domain.ValidID(id) {
		writeFailure(w, r, domain.ErrNotFound)
		return "", false
	}
	return id, true
}

func writeFailure(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, domain.ErrNotFound):
		writeError(w, http.StatusNotFound, "policy not found")
	case errors.Is(err, domain.ErrInvalid):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, domain.ErrDependency):
		// The detail names the failing dependency, never data; it is logged, not returned.
		slog.ErrorContext(r.Context(), "configuration check failed", "error", err)
		writeError(w, http.StatusBadGateway, "the catalog is unavailable")
	default:
		slog.ErrorContext(r.Context(), "request failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{
		"code": strconv.Itoa(status), "reason": http.StatusText(status), "message": message, "status": strconv.Itoa(status),
	})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		slog.Error("failed to encode response", "error", err)
	}
}
