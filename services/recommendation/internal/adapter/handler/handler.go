// Package handler serves the TMF680 Recommendation Management REST API.
package handler

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"

	"tmf/services/recommendation/internal/core/domain"
	"tmf/services/recommendation/internal/core/ports"
)

// API path and limits.
const (
	basePath       = "/tmf-api/recommendationManagement/v4"
	queryPath      = basePath + "/queryProductRecommendation"
	maxBodyBytes   = 1 << 20
	DefaultLimit   = 5
	MaxLimit       = 20
	roleCustomer   = "customer"
	itemType       = "ProductRecommendationItem"
	resourceType   = "QueryProductRecommendation"
	maxPartyIDSize = 128
)

// customerID is what an id may look like: it is passed on to other services, so only plain
// identifier characters are admitted.
var customerID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]*$`)

// HTTP serves the REST API.
type HTTP struct {
	svc   ports.Recommender
	newID func() string
}

// NewHTTP wires the API to the use case; newID is the id source of the query resources.
func NewHTTP(svc ports.Recommender, newID func() string) *HTTP { return &HTTP{svc: svc, newID: newID} }

// Register mounts the endpoint on mux.
func (h *HTTP) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST "+queryPath, h.query)
}

func (h *HTTP) query(w http.ResponseWriter, r *http.Request) {
	var req queryRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "request body is not valid JSON")
		return
	}
	id, ok := customerOf(req.RelatedParty)
	if !ok {
		writeError(w, http.StatusBadRequest, "relatedParty must hold the customer (role customer) with a valid id")
		return
	}
	limit := DefaultLimit
	if req.Limit != nil {
		limit = *req.Limit
		if limit < 1 || limit > MaxLimit {
			writeError(w, http.StatusBadRequest, "limit must be between 1 and "+strconv.Itoa(MaxLimit))
			return
		}
	}

	items, err := h.svc.Recommend(r.Context(), id, limit)
	switch {
	case errors.Is(err, domain.ErrCustomerNotFound):
		writeError(w, http.StatusNotFound, "customer not found")
		return
	case err != nil:
		// The customer id is an opaque id; the error names the failing dependency, never data.
		slog.ErrorContext(r.Context(), "recommendation failed", "customerId", id, "error", err)
		writeError(w, http.StatusBadGateway, "a service the recommendation depends on is unavailable")
		return
	}

	out := make([]recommendationItem, len(items))
	for i, it := range items {
		out[i] = toItem(i+1, it)
	}
	slog.InfoContext(r.Context(), "recommendation computed", "customerId", id, "items", len(out))
	writeJSON(w, http.StatusCreated, queryResponse{
		ID: h.newID(), Type: resourceType,
		RelatedParty: []relatedParty{{ID: id, Role: roleCustomer}}, Items: out,
	})
}

// customerOf picks the customer from the related parties: the first with role "customer", else
// the first without a role.
func customerOf(parties []relatedParty) (string, bool) {
	for _, want := range []string{roleCustomer, ""} {
		for _, p := range parties {
			if p.Role == want {
				return p.ID, len(p.ID) <= maxPartyIDSize && customerID.MatchString(p.ID)
			}
		}
	}
	return "", false
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, apiError{Code: strconv.Itoa(status), Reason: http.StatusText(status), Message: message, Status: strconv.Itoa(status)})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		slog.Error("failed to encode response", "error", err)
	}
}
