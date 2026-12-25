// Package handler adapts the TMF673 and TMF645 REST API and the GIS RPC query to the use case.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/core/ports"
)

// API paths.
const (
	addressBase       = "/tmf-api/geographicAddressManagement/v4"
	qualifyBase       = "/tmf-api/serviceQualificationManagement/v4"
	maxBodyBytes      = 1 << 20
	maxCheckItems     = 20
	dateLayout        = time.RFC3339
	itemStateDone     = "done"
	resultQualified   = "qualified"
	resultUnqualified = "unqualified"
)

// HTTP serves the REST API.
type HTTP struct {
	svc   ports.AddressService
	now   func() time.Time
	newID func() string
}

// NewHTTP wires the API to the use case; now and newID are the clock and the id source of the
// validation and check resources.
func NewHTTP(svc ports.AddressService, now func() time.Time, newID func() string) *HTTP {
	return &HTTP{svc: svc, now: now, newID: newID}
}

// Register mounts the three endpoints on mux.
func (h *HTTP) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST "+addressBase+"/geographicAddressValidation", h.validate)
	mux.HandleFunc("GET "+addressBase+"/geographicAddress/{id}", h.retrieve)
	mux.HandleFunc("POST "+qualifyBase+"/checkServiceQualification", h.check)
}

func (h *HTTP) validate(w http.ResponseWriter, r *http.Request) {
	var req validationRequest
	if !decode(w, r, &req) {
		return
	}
	if req.Submitted == nil {
		writeError(w, http.StatusBadRequest, "submittedGeographicAddress is required")
		return
	}
	v, err := h.svc.Validate(r.Context(), req.Submitted.domain())
	if err != nil {
		internalError(w, "failed to validate address", err)
		return
	}
	id := h.newID()
	resp := validationResponse{
		ID: id, Type: "GeographicAddressValidation",
		ValidationState: itemStateDone, ValidationResult: "fail", ValidationDate: h.now().UTC().Format(dateLayout),
		Submitted: fromDomain(v.Address), ValidationFailures: v.Failures,
	}
	if v.Valid() {
		valid := h.resource(v.ID, v.Address)
		resp.ValidationResult, resp.Valid = "success", &valid
	}
	writeJSON(w, http.StatusCreated, resp)
}

func (h *HTTP) retrieve(w http.ResponseWriter, r *http.Request) {
	got, err := h.svc.Retrieve(r.Context(), r.PathValue("id"))
	if errors.Is(err, domain.ErrUnknownAddress) {
		writeError(w, http.StatusNotFound, "geographic address not found")
		return
	}
	if err != nil {
		internalError(w, "failed to retrieve address", err)
		return
	}
	writeJSON(w, http.StatusOK, h.resource(got.ID, got.Address))
}

// internalError answers 500 without detail and logs the failure; the error is the repository's
// and carries no address (the logging test pins that).
func internalError(w http.ResponseWriter, what string, err error) {
	slog.Error(what, "error", err)
	writeError(w, http.StatusInternalServerError, "internal error")
}

// resource is the TMF673 GeographicAddress with its id and href.
func (h *HTTP) resource(id string, a domain.Address) geographicAddress {
	g := fromDomain(a)
	g.ID, g.Href = id, addressBase+"/geographicAddress/"+id
	return g
}

func (h *HTTP) check(w http.ResponseWriter, r *http.Request) {
	var req checkRequest
	if !decode(w, r, &req) {
		return
	}
	if len(req.Items) == 0 || len(req.Items) > maxCheckItems {
		writeError(w, http.StatusBadRequest, "serviceQualificationItem must hold 1 to "+strconv.Itoa(maxCheckItems)+" items")
		return
	}
	items := make([]resultItem, 0, len(req.Items))
	for i, in := range req.Items {
		if len(in.Service.Place) == 0 {
			writeError(w, http.StatusBadRequest, "serviceQualificationItem["+strconv.Itoa(i)+"].service.place is required")
			return
		}
		item, err := h.assess(r.Context(), in)
		if err != nil {
			internalError(w, "failed to check feasibility", err)
			return
		}
		items = append(items, item)
	}
	id := h.newID()
	writeJSON(w, http.StatusCreated, checkResponse{
		ID: id, Type: "CheckServiceQualification",
		State: itemStateDone, EffectiveQualificationDate: h.now().UTC().Format(dateLayout), Items: items,
	})
}

func (h *HTTP) assess(ctx context.Context, in checkItem) (resultItem, error) {
	p := in.Service.Place[0]
	a, f, err := h.svc.CheckFeasibility(ctx, p.domain())
	if err != nil {
		return resultItem{}, err
	}
	out := resultItem{ID: in.ID, State: itemStateDone, QualificationResult: resultQualified,
		Service: checkService{Specification: in.Service.Specification, Place: []place{{Role: p.Role, geographicAddress: fromDomain(a)}}}}
	if f.Feasible {
		out.Service.Characteristic = []characteristic{{Name: "zoneId", Value: f.Zone}, {Name: "technology", Value: f.Technology}}
		return out, nil
	}
	out.QualificationResult = resultUnqualified
	out.Unavailability = []reason{{Code: f.Reason, Label: reasonLabel(f)}}
	return out, nil
}

func reasonLabel(f domain.Feasibility) string {
	if f.Reason == domain.ReasonOutOfFootprint {
		return "the address is outside the network footprint"
	}
	label := "the address is invalid"
	for _, fl := range f.Failures {
		label += "; " + fl.Field + " " + fl.Reason
	}
	return label
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "request body is not valid JSON")
		return false
	}
	return true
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
