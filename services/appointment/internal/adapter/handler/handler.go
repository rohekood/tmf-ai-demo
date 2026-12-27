// Package handler is the REST adapter: TMF646 Appointment Management (searchTimeSlot and
// appointment) and TMF697 Work Order (workOrder), JSON over HTTP in front of the scheduling use
// case.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"tmf/pkg/rabbitmq"
	"tmf/services/appointment/internal/core/domain"
	"tmf/services/appointment/internal/core/ports"
)

const (
	// AppointmentBase is the TMF646 API root.
	AppointmentBase = "/tmf-api/appointment/v4"
	// SearchPath is the TMF646 searchTimeSlot collection.
	SearchPath = AppointmentBase + "/searchTimeSlot"
	// AppointmentPath is the TMF646 appointment collection.
	AppointmentPath = AppointmentBase + "/appointment"
	// WorkOrderPath is the TMF697 workOrder collection.
	WorkOrderPath = "/tmf-api/workOrderManagement/v4/workOrder"
	// TechnicianPath is the admin collection of technicians with their shifts and coverage areas:
	// an extension next to TMF697 (which has no technician resource), see docs/ARCHITECTURE.md.
	TechnicianPath = "/tmf-api/workOrderManagement/v4/technician"

	maxBodyBytes = 1 << 20
	defaultLimit = 100
	maxLimit     = 500
)

// Handler serves the three resources.
type Handler struct {
	svc ports.Scheduling
	now func() time.Time
}

// New returns a Handler over svc.
func New(svc ports.Scheduling) *Handler { return &Handler{svc: svc, now: time.Now} }

// Register mounts the routes and a JSON 404 for every other path on mux.
func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST "+SearchPath, h.search)
	mux.HandleFunc("POST "+AppointmentPath, h.book)
	mux.HandleFunc("GET "+AppointmentPath, h.listAppointments)
	mux.HandleFunc("GET "+AppointmentPath+"/{id}", h.getAppointment)
	mux.HandleFunc("PATCH "+AppointmentPath+"/{id}", h.patchAppointment)
	mux.HandleFunc("GET "+WorkOrderPath, h.listWorkOrders)
	mux.HandleFunc("GET "+WorkOrderPath+"/{id}", h.getWorkOrder)
	mux.HandleFunc("PATCH "+WorkOrderPath+"/{id}", h.patchWorkOrder)
	h.registerTechnicians(mux)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	})
}

func (h *Handler) search(w http.ResponseWriter, r *http.Request) {
	var in searchDTO
	if !decodeBody(w, r, &in) {
		return
	}
	req, ok := in.toRequest()
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", "invalid date in the request body")
		return
	}
	slots, err := h.svc.SearchTimeSlots(r.Context(), req)
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, searchResult(in, slots, h.now()))
}

func (h *Handler) book(w http.ResponseWriter, r *http.Request) {
	var in appointmentDTO
	if !decodeBody(w, r, &in) {
		return
	}
	req, ok := in.toRequest()
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", "validFor needs a startDateTime and an endDateTime in RFC 3339")
		return
	}
	a, _, err := h.svc.Book(r.Context(), req)
	if err != nil {
		writeFailure(w, err)
		return
	}
	w.Header().Set("Location", AppointmentPath+"/"+a.ID)
	writeJSON(w, http.StatusCreated, fromAppointment(a))
}

// patchAppointment cancels or reschedules an appointment: {"status":"cancelled"} or
// {"validFor":{...}} (optionally with a relatedParty of role technician). Anything else, or both
// together, is a 400.
func (h *Handler) patchAppointment(w http.ResponseWriter, r *http.Request) {
	if !isPatchMediaType(r.Header.Get("Content-Type")) {
		writeError(w, http.StatusUnsupportedMediaType, "unsupportedMediaType",
			"Content-Type must be application/merge-patch+json or application/json")
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in appointmentPatchDTO
	if !decodeBody(w, r, &in) {
		return
	}
	var (
		a   *domain.Appointment
		err error
	)
	switch {
	case in.Status != "" && in.Status != domain.AppointmentCancelled:
		writeError(w, http.StatusBadRequest, "invalidBody", "status can only be set to cancelled")
		return
	case in.Status != "" && in.ValidFor != nil:
		writeError(w, http.StatusBadRequest, "invalidBody", "cancel (status) or reschedule (validFor), not both")
		return
	case in.Status != "":
		a, err = h.svc.Cancel(r.Context(), id)
	case in.ValidFor != nil:
		req, valid := in.toReschedule()
		if !valid {
			writeError(w, http.StatusBadRequest, "badRequest", "validFor needs a startDateTime and an endDateTime in RFC 3339")
			return
		}
		a, err = h.svc.Reschedule(r.Context(), id, req)
	default:
		writeError(w, http.StatusBadRequest, "invalidBody", "send status cancelled to cancel or validFor to reschedule")
		return
	}
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromAppointment(a))
}

func (h *Handler) getAppointment(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	a, err := h.svc.GetAppointment(r.Context(), id)
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromAppointment(a))
}

func (h *Handler) listAppointments(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeBadPaging(w)
		return
	}
	items, total, err := h.svc.ListAppointments(r.Context(), ports.AppointmentFilter{
		OrderID: q.Get("relatedEntity.id"), Status: q.Get("status"), Offset: offset, Limit: limit,
	})
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]appointmentDTO, len(items))
	for i, a := range items {
		out[i] = fromAppointment(a)
	}
	writePage(w, total, out)
}

func (h *Handler) getWorkOrder(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	wo, err := h.svc.GetWorkOrder(r.Context(), id)
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromWorkOrder(wo))
}

func (h *Handler) listWorkOrders(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeBadPaging(w)
		return
	}
	if apptID := q.Get("appointment.id"); apptID != "" {
		if !isCanonicalUUID(apptID) {
			writeError(w, http.StatusBadRequest, "badRequest", "appointment.id must be a canonical UUID")
			return
		}
	}
	items, total, err := h.svc.ListWorkOrders(r.Context(), ports.WorkOrderFilter{
		OrderID: q.Get("relatedEntity.id"), State: q.Get("state"), AppointmentID: q.Get("appointment.id"),
		Offset: offset, Limit: limit,
	})
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]workOrderDTO, len(items))
	for i, wo := range items {
		out[i] = fromWorkOrder(wo)
	}
	writePage(w, total, out)
}

// patchWorkOrder moves a work order: {"state": "inProgress"} or {"state": "completed"} (completing
// it is how the first slice triggers the completion event: a field app or an operator calls it), or
// reassigns it: {"relatedParty": [{"id": "TECH-002", "role": "technician"}]}. A state and a
// technician together, a relatedParty without a technician, more than one technician entry and
// any entry whose role is not technician are a 400.
func (h *Handler) patchWorkOrder(w http.ResponseWriter, r *http.Request) {
	if !isPatchMediaType(r.Header.Get("Content-Type")) {
		writeError(w, http.StatusUnsupportedMediaType, "unsupportedMediaType",
			"Content-Type must be application/merge-patch+json or application/json")
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in struct {
		State        string   `json:"state"`
		RelatedParty []refDTO `json:"relatedParty"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	var (
		wo  *domain.WorkOrder
		err error
	)
	if len(in.RelatedParty) == 0 {
		if in.State == "" { // an empty patch, an empty or null relatedParty: nothing to do
			writeError(w, http.StatusBadRequest, "invalidBody", "send a state or a relatedParty with a technician")
			return
		}
		wo, err = h.svc.ChangeWorkOrderState(r.Context(), id, in.State)
	} else {
		// Exactly one entry, with role technician and an id: anything else is ambiguous and refused
		// (counted by entries, not ids, so an id-less entry cannot hide a second one).
		if len(in.RelatedParty) > 1 {
			writeError(w, http.StatusBadRequest, "invalidBody", "relatedParty takes one technician entry")
			return
		}
		p := in.RelatedParty[0]
		switch {
		case p.Role != roleTechnician:
			writeError(w, http.StatusBadRequest, "invalidBody", "relatedParty entries must have role technician")
			return
		case in.State != "":
			writeError(w, http.StatusBadRequest, "invalidBody", "change the state or the technician, not both")
			return
		case p.ID == "":
			writeError(w, http.StatusBadRequest, "invalidBody", "relatedParty needs an entry with role technician and an id")
			return
		}
		technician := p.ID
		wo, err = h.svc.AssignTechnician(r.Context(), id, technician)
	}
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromWorkOrder(wo))
}

// isCanonicalUUID reports whether s is a UUID in its canonical form: 36 characters, lower-case
// hex with hyphens. uuid.Parse alone also accepts 32-hex, braced, urn:uuid and upper-case forms.
func isCanonicalUUID(s string) bool {
	u, err := uuid.Parse(s)
	return err == nil && u.String() == s
}

// pathID returns the {id} path value when it is a canonical UUID. Appointments and work orders are
// keyed by UUID (the service hands out canonical ones), so any other spelling names nothing: it
// answers 404 without reaching the database (which would fail the uuid column cast and log an
// error), as the agreement service does.
func pathID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("id")
	if !isCanonicalUUID(id) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
		return "", false
	}
	return id, true
}

func writeBadPaging(w http.ResponseWriter) {
	writeError(w, http.StatusBadRequest, "badRequest",
		"offset must be 0 or more and limit between 1 and "+strconv.Itoa(maxLimit))
}

func writePage(w http.ResponseWriter, total int, body any) {
	w.Header().Set("X-Total-Count", strconv.Itoa(total))
	writeJSON(w, http.StatusOK, body)
}

// isPatchMediaType reports whether the Content-Type header names a media type a merge patch may
// be sent as; parameters such as charset are ignored.
func isPatchMediaType(header string) bool {
	mediaType, _, err := mime.ParseMediaType(header)
	return err == nil && (mediaType == "application/merge-patch+json" || mediaType == "application/json")
}

// paging parses offset (default 0) and limit (default 100, at most 500); ok is false for a value
// that is not an integer in range.
func paging(offsetRaw, limitRaw string) (offset, limit int, ok bool) {
	offset, limit = 0, defaultLimit
	var err error
	if offsetRaw != "" {
		if offset, err = strconv.Atoi(offsetRaw); err != nil || offset < 0 {
			return 0, 0, false
		}
	}
	if limitRaw != "" {
		if limit, err = strconv.Atoi(limitRaw); err != nil || limit < 1 || limit > maxLimit {
			return 0, 0, false
		}
	}
	return offset, limit, true
}

// decodeBody reads one JSON document of at most maxBodyBytes into v. Unknown fields are
// ignored, as TMF clients send read-only and extension fields. It answers the error itself and
// reports false when the body is unusable.
func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	err := dec.Decode(v)
	if err == nil {
		// A second document is not a valid request.
		if _, extra := dec.Token(); !errors.Is(extra, io.EOF) {
			err = errors.New("unexpected data after the JSON document")
		}
	}
	if err == nil {
		return true
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "payloadTooLarge", "request body is larger than 1 MiB")
		return false
	}
	writeError(w, http.StatusBadRequest, "badRequest", "request body is not valid JSON for this resource")
	return false
}

// writeFailure maps a use case error to its status. Anything unrecognised is a 500 whose cause
// is logged and never sent to the client.
func writeFailure(w http.ResponseWriter, err error) {
	switch {
	case domain.IsValidation(err):
		writeError(w, http.StatusBadRequest, "invalidBody", err.Error())
	case errors.Is(err, domain.ErrNotFound):
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	case errors.Is(err, domain.ErrSlotUnavailable), errors.Is(err, domain.ErrInvalidTransition), errors.Is(err, domain.ErrAlreadyExists):
		writeError(w, http.StatusConflict, "conflict", err.Error())
	case errors.Is(err, domain.ErrWorkforceUnavailable):
		slog.Error("the field workforce system is unavailable", "error", err)
		writeError(w, http.StatusServiceUnavailable, "workforceUnavailable", "the field workforce system is unavailable, try again later")
	case errors.Is(err, domain.ErrNotSupported):
		writeError(w, http.StatusNotImplemented, "notSupported", "the configured workforce system owns this: it cannot be changed here")
	default:
		slog.Error("appointment request failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internalError", "internal error")
	}
}

type errorBody struct {
	Code    string `json:"code"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
	Status  string `json:"status"`
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, errorBody{Code: code, Reason: http.StatusText(status), Message: message, Status: strconv.Itoa(status)})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("failed to write the response", "error", err)
	}
}

// Middleware carries the request's identity into its context and logs it. X-Correlation-ID is
// echoed (or generated when absent) and X-User-ID is the acting user the audit trigger records;
// the probe paths are not logged.
func Middleware(next http.Handler, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		correlationID := r.Header.Get(rabbitmq.HeaderCorrelationID)
		if correlationID == "" {
			correlationID = uuid.NewString()
		}
		user := r.Header.Get(rabbitmq.HeaderUserID)
		w.Header().Set(rabbitmq.HeaderCorrelationID, correlationID)
		ctx := context.WithValue(r.Context(), rabbitmq.ContextKeyCorrelationID, correlationID)
		if user != "" {
			ctx = context.WithValue(ctx, rabbitmq.ContextKeyUserID, user)
		}

		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		start := time.Now()
		next.ServeHTTP(rec, r.WithContext(ctx))

		switch r.URL.Path {
		case "/healthz", "/readyz", "/health":
			return
		}
		logger.Info("request", "method", r.Method, "path", r.URL.Path, "status", rec.status,
			"duration_ms", time.Since(start).Milliseconds(), "correlation_id", correlationID, "user", user)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}
