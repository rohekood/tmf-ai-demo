// Package handler adapts the TMF673 and TMF645 REST API and the GIS RPC query to the use case.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"time"
	"unicode/utf8"

	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/core/ports"
)

// API paths.
const (
	addressBase      = "/tmf-api/geographicAddressManagement/v4"
	qualifyBase      = "/tmf-api/serviceQualificationManagement/v4"
	maxBodyBytes     = 1 << 20
	maxCheckItems    = 20
	maxFieldRunes    = 200
	defaultListLimit = 20
	maxListLimit     = 100
	maxListOffset    = 10000
	dateLayout       = time.RFC3339
)

// HTTP serves the REST API.
type HTTP struct {
	svc ports.AddressService
	now func() time.Time
}

// NewHTTP wires the API to the use case; now is the clock of the validation and check resources.
func NewHTTP(svc ports.AddressService, now func() time.Time) *HTTP {
	return &HTTP{svc: svc, now: now}
}

// Register mounts the endpoints on mux.
func (h *HTTP) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST "+addressBase+"/geographicAddressValidation", h.validate)
	mux.HandleFunc("GET "+addressBase+"/geographicAddressValidation/{id}", h.retrieveValidation)
	mux.HandleFunc("GET "+addressBase+"/geographicAddress/{id}", h.retrieve)
	mux.HandleFunc("POST "+qualifyBase+"/checkServiceQualification", h.check)
	mux.HandleFunc("GET "+qualifyBase+"/checkServiceQualification", h.listChecks)
	mux.HandleFunc("GET "+qualifyBase+"/checkServiceQualification/{id}", h.retrieveCheck)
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
	if name := controlIn(req.Submitted.fields("submittedGeographicAddress")...); name != "" {
		writeError(w, http.StatusBadRequest, name+" must not contain control characters")
		return
	}
	v, err := h.svc.Validate(r.Context(), req.Submitted.domain(), req.ProvideAlternative)
	if err != nil {
		internalError(w, "failed to validate address", err)
		return
	}
	rec := domain.Validation{
		State: domain.StateDone, Result: v.Result(), Date: h.now().UTC(), Submitted: v.Address,
		Failures: v.Failures, Missing: v.Missing, Alternatives: v.Alternatives, AddressID: v.ID, ProvideAlternative: req.ProvideAlternative,
	}
	stored, err := h.svc.SaveValidation(r.Context(), rec)
	if err != nil {
		internalError(w, "failed to store validation", err)
		return
	}
	writeJSON(w, http.StatusCreated, h.validationResource(stored))
}

func (h *HTTP) retrieveValidation(w http.ResponseWriter, r *http.Request) {
	v, err := h.svc.GetValidation(r.Context(), r.PathValue("id"))
	if errors.Is(err, domain.ErrUnknownResource) {
		writeError(w, http.StatusNotFound, "geographic address validation not found")
		return
	}
	if err != nil {
		internalError(w, "failed to retrieve validation", err)
		return
	}
	writeJSON(w, http.StatusOK, h.validationResource(v))
}

// validationResource is the TMF673 GeographicAddressValidation with its id and href.
func (h *HTTP) validationResource(v domain.Validation) validationResponse {
	resp := validationResponse{
		ID: v.ID, Href: addressBase + "/geographicAddressValidation/" + v.ID, Type: "GeographicAddressValidation",
		ValidationState: v.State, ValidationResult: v.Result, ValidationDate: v.Date.UTC().Format(dateLayout),
		Submitted: fromDomain(v.Submitted), ValidationFailures: v.Failures,
	}
	if v.AddressID != "" {
		valid := h.resource(v.AddressID, v.Submitted)
		resp.Valid = &valid
	}
	resp.ProvideAlternative = v.ProvideAlternative
	resp.ValidationMissing = v.Missing
	for _, a := range v.Alternatives {
		resp.Alternates = append(resp.Alternates, fromDomain(a))
	}
	return resp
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
	rec := domain.Check{State: domain.StateDone, Date: h.now().UTC(), Items: make([]domain.CheckItem, 0, len(req.Items))}
	for i, in := range req.Items {
		prefix := "serviceQualificationItem[" + strconv.Itoa(i) + "]"
		if len(in.Service.Place) == 0 {
			writeError(w, http.StatusBadRequest, prefix+".service.place is required")
			return
		}
		if tooLong(in.ID, in.Service.Place[0].Role, specID(in.Service)) {
			writeError(w, http.StatusBadRequest, prefix+": id, role and serviceSpecification.id are at most "+strconv.Itoa(maxFieldRunes)+" characters")
			return
		}
		p := in.Service.Place[0]
		if name := controlIn(append([]field{
			{prefix + ".id", in.ID}, {prefix + ".service.serviceSpecification.id", specID(in.Service)}, {prefix + ".service.place[0].role", p.Role},
		}, p.fields(prefix+".service.place[0]")...)...); name != "" {
			writeError(w, http.StatusBadRequest, name+" must not contain control characters")
			return
		}
		item, err := h.assess(r.Context(), in)
		if err != nil {
			internalError(w, "failed to check feasibility", err)
			return
		}
		rec.Items = append(rec.Items, item)
	}
	stored, err := h.svc.SaveCheck(r.Context(), rec)
	if err != nil {
		internalError(w, "failed to store check", err)
		return
	}
	writeJSON(w, http.StatusCreated, h.checkResource(stored))
}

func specID(s checkService) string {
	if s.Specification == nil {
		return ""
	}
	return s.Specification.ID
}

// field is a named input value, for an error message that names what was refused (never the value).
type field struct{ name, value string }

// controlIn returns the name of the first field that holds a control character, or "".
func controlIn(fields ...field) string {
	for _, f := range fields {
		if domain.HasControl(f.value) {
			return f.name
		}
	}
	return ""
}

func tooLong(values ...string) bool {
	for _, v := range values {
		if utf8.RuneCountInString(v) > maxFieldRunes {
			return true
		}
	}
	return false
}

func (h *HTTP) retrieveCheck(w http.ResponseWriter, r *http.Request) {
	c, err := h.svc.GetCheck(r.Context(), r.PathValue("id"))
	if errors.Is(err, domain.ErrUnknownResource) {
		writeError(w, http.StatusNotFound, "check service qualification not found")
		return
	}
	if err != nil {
		internalError(w, "failed to retrieve check", err)
		return
	}
	writeJSON(w, http.StatusOK, h.checkResource(c))
}

// listChecks answers GET checkServiceQualification: a page of the stored checks, newest first.
// Query: limit (1 to 100, default 20), offset (0 to 10000), serviceSpecification.id and
// qualificationResult (qualified or unqualified; with the specification, on the same item). Any
// other parameter, a repeated one or an invalid value is a 400. X-Total-Count is the number of
// matches, X-Result-Count the size of the page.
func (h *HTTP) listChecks(w http.ResponseWriter, r *http.Request) {
	f, msg := parseCheckFilter(r.URL.Query())
	if msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	checks, total, err := h.svc.ListChecks(r.Context(), f)
	if err != nil {
		internalError(w, "failed to list checks", err)
		return
	}
	out := make([]checkResponse, len(checks))
	for i, c := range checks {
		out[i] = h.checkResource(c)
	}
	w.Header().Set("X-Total-Count", strconv.Itoa(total))
	w.Header().Set("X-Result-Count", strconv.Itoa(len(out)))
	writeJSON(w, http.StatusOK, out)
}

// parseCheckFilter validates the query of the list; the message is empty when it is valid.
func parseCheckFilter(q url.Values) (domain.CheckFilter, string) {
	f := domain.CheckFilter{Limit: defaultListLimit}
	for name, values := range q {
		if len(values) != 1 {
			return f, "query parameter " + name + " must be given once"
		}
		v := values[0]
		switch name {
		case "limit":
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > maxListLimit {
				return f, "limit must be an integer from 1 to " + strconv.Itoa(maxListLimit)
			}
			f.Limit = n
		case "offset":
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 || n > maxListOffset {
				return f, "offset must be an integer from 0 to " + strconv.Itoa(maxListOffset)
			}
			f.Offset = n
		case "serviceSpecification.id":
			if v == "" || tooLong(v) {
				return f, "serviceSpecification.id must be 1 to " + strconv.Itoa(maxFieldRunes) + " characters"
			}
			if domain.HasControl(v) {
				return f, "serviceSpecification.id must not contain control characters"
			}
			f.SpecificationID = v
		case "qualificationResult":
			if v != domain.ResultQualified && v != domain.ResultUnqualified {
				return f, "qualificationResult must be qualified or unqualified"
			}
			f.Result = v
		default:
			return f, "unknown query parameter " + name
		}
	}
	return f, ""
}

// checkResource is the TMF645 CheckServiceQualification with its href.
func (h *HTTP) checkResource(c domain.Check) checkResponse {
	items := make([]resultItem, len(c.Items))
	for i, it := range c.Items {
		out := resultItem{ID: it.ID, State: c.State, QualificationResult: it.Result(),
			Service: checkService{Place: []place{{Role: it.Role, geographicAddress: fromDomain(it.Address)}}}}
		if it.SpecificationID != "" {
			out.Service.Specification = &ref{ID: it.SpecificationID}
		}
		if it.Feasible {
			out.Service.Characteristic = []characteristic{{Name: "zoneId", Value: it.Zone}, {Name: "technology", Value: it.Technology}}
		} else {
			out.Unavailability = []reason{{Code: it.Reason, Label: it.Label}}
		}
		items[i] = out
	}
	return checkResponse{
		ID: c.ID, Href: qualifyBase + "/checkServiceQualification/" + c.ID, Type: "CheckServiceQualification",
		State: c.State, EffectiveQualificationDate: c.Date.UTC().Format(dateLayout), Items: items,
	}
}

func (h *HTTP) assess(ctx context.Context, in checkItem) (domain.CheckItem, error) {
	p := in.Service.Place[0]
	spec := specID(in.Service)
	a, f, err := h.svc.AssessService(ctx, spec, p.domain())
	if err != nil {
		return domain.CheckItem{}, err
	}
	item := domain.CheckItem{ID: in.ID, SpecificationID: spec, Role: p.Role, Address: a, Feasible: f.Feasible}
	if f.Feasible {
		item.Zone, item.Technology = f.Zone, f.Technology
	} else {
		item.Reason, item.Label = f.Reason, reasonLabel(f)
	}
	return item, nil
}

func reasonLabel(f domain.Feasibility) string {
	switch f.Reason {
	case domain.ReasonOutOfFootprint:
		return "the address is outside the network footprint"
	case domain.ReasonTechnologyUnavailable:
		return "the technology offered at the address cannot deliver the service specification"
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
