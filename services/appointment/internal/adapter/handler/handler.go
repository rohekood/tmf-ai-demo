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

	"tmf/pkg/apiauth"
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

// The scopes the API checks (docs/architecture/API_AUTH.md). A plain scope is a customer's: it needs
// the customer claim and reaches the customer's own appointments only. A ...:any scope is the
// operator's, the field role's or a calling service's and reaches every record. An operation with
// only an :any scope has no customer variant.
const (
	// ScopeRead and ScopeReadAny read appointments and search the free time slots.
	ScopeRead    = "appointment:read"
	ScopeReadAny = "appointment:read:any"
	// ScopeUpdate and ScopeUpdateAny cancel and reschedule an appointment.
	ScopeUpdate    = "appointment:update"
	ScopeUpdateAny = "appointment:update:any"
	// ScopeCreateAny books an appointment. A customer books through the BFF, which checks that the
	// order is the customer's: this service cannot, so a customer token never books directly.
	ScopeCreateAny = "appointment:create:any"
	// ScopeWorkOrderReadAny reads work orders: the field job of a technician, never a customer's.
	ScopeWorkOrderReadAny = "workorder:read:any"
	// ScopeWorkOrderUpdateAny moves or reassigns a work order: held by the operator and field roles.
	ScopeWorkOrderUpdateAny = "workorder:update:any"
	// ScopeTechnicianManageAny reads and changes the technicians, their shifts and areas (operator).
	ScopeTechnicianManageAny = "technician:manage:any"
)

// CustomerFilter is the TMF query parameter that lists one customer's appointments.
const CustomerFilter = "relatedParty.id"

// Handler serves the resources. Every request needs a valid bearer token (a 401 otherwise, also for
// an unknown path) and the scope of its operation (a 403 otherwise); a customer token reaches its
// own appointments only, and another customer's appointment answers the same 404 as an unknown id,
// so the API does not reveal which ids exist.
type Handler struct {
	svc  ports.Scheduling
	auth apiauth.Authenticator
	now  func() time.Time
}

// New returns a Handler over svc that accepts the tokens auth accepts.
func New(svc ports.Scheduling, auth apiauth.Authenticator) *Handler {
	return &Handler{svc: svc, auth: auth, now: time.Now}
}

// Register mounts the routes and a JSON 404 for every other path on mux, each behind the token
// check, so no route is reachable without a token. The caller's identity (the token's subject,
// never a header the caller sent) is the audit user of what the request changes.
func (h *Handler) Register(mux *http.ServeMux) {
	h.route(mux, "POST "+SearchPath, h.search)
	h.route(mux, "POST "+AppointmentPath, h.book)
	h.route(mux, "GET "+AppointmentPath, h.listAppointments)
	h.route(mux, "GET "+AppointmentPath+"/{id}", h.getAppointment)
	h.route(mux, "PATCH "+AppointmentPath+"/{id}", h.patchAppointment)
	h.route(mux, "GET "+WorkOrderPath, h.listWorkOrders)
	h.route(mux, "GET "+WorkOrderPath+"/{id}", h.getWorkOrder)
	h.route(mux, "PATCH "+WorkOrderPath+"/{id}", h.patchWorkOrder)
	h.registerTechnicians(mux)
	h.route(mux, "/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	})
}

// route mounts fn on pattern behind the token check and the audit identity.
func (h *Handler) route(mux *http.ServeMux, pattern string, fn http.HandlerFunc) {
	mux.Handle(pattern, apiauth.Middleware(h.auth)(identity(fn)))
}

// identity puts the authenticated caller on the context as the audit user.
func identity(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if p, _ := apiauth.PrincipalFrom(ctx); p.Subject != "" {
			ctx = context.WithValue(ctx, rabbitmq.ContextKeyUserID, p.Subject)
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// reach is what the caller's token lets it touch. all is true for an operator, the field role or
// a service; otherwise the caller is a customer and owner is the customer id its appointments are
// limited to.
type reach struct {
	all   bool
	owner string
}

// owns reports whether the caller may touch an appointment of customerID (a customer caller always
// has an owner, so an appointment without a customer is nobody's).
func (r reach) owns(customerID string) bool { return r.all || customerID == r.owner }

// access decides what the caller may do. anyScope is the scope that reaches every record, ownScope
// the customer's (empty when the operation has none). ok is false when the caller lacks the scope
// (a 403 was written), also for a customer token that carries no customer, which owns nothing.
func access(w http.ResponseWriter, r *http.Request, anyScope, ownScope string) (reach, bool) {
	p, _ := apiauth.PrincipalFrom(r.Context())
	if p.HasScope(anyScope) {
		return reach{all: true}, true
	}
	if ownScope != "" && p.HasScope(ownScope) && p.CustomerID != "" {
		return reach{owner: domain.CanonicalCustomerID(p.CustomerID)}, true
	}
	need, msg := anyScope, "the token does not allow this: it needs the "+anyScope+" scope"
	if ownScope != "" {
		need, msg = ownScope, "the token does not allow this: it needs the "+ownScope+" scope and a customer, or "+anyScope
	}
	forbidden(w, need, msg)
	return reach{}, false
}

func (h *Handler) search(w http.ResponseWriter, r *http.Request) {
	if _, ok := access(w, r, ScopeReadAny, ScopeRead); !ok {
		return
	}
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
	if _, ok := access(w, r, ScopeCreateAny, ""); !ok {
		return
	}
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
	rc, ok := access(w, r, ScopeUpdateAny, ScopeUpdate)
	if !ok {
		return
	}
	if !isPatchMediaType(r.Header.Get("Content-Type")) {
		writeError(w, http.StatusUnsupportedMediaType, "unsupportedMediaType",
			"Content-Type must be application/merge-patch+json or application/json")
		return
	}
	id, ok := pathID(w, r)
	if !ok || !h.ownedAppointment(w, r, rc, id) {
		return
	}
	var in appointmentPatchDTO
	if !decodeBody(w, r, &in) {
		return
	}
	if !rc.all && namesTechnician(in.RelatedParty) {
		// Choosing the technician is the operator's; a customer takes the first free one.
		forbidden(w, ScopeUpdateAny, "the token does not allow choosing a technician: it needs the "+ScopeUpdateAny+" scope")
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

// ownedAppointment reports whether the caller may change the appointment id. An operator's
// reach is every appointment, so it is not read first; a customer's is read, and one that is not the
// customer's, or does not exist, is a 404 (written here).
func (h *Handler) ownedAppointment(w http.ResponseWriter, r *http.Request, rc reach, id string) bool {
	if rc.all {
		return true
	}
	_, ok := h.readAppointment(w, r, rc, id)
	return ok
}

// readAppointment returns the appointment id when the caller may touch it; otherwise it has
// written the answer (404 for an unknown one and for another customer's).
func (h *Handler) readAppointment(w http.ResponseWriter, r *http.Request, rc reach, id string) (*domain.Appointment, bool) {
	a, err := h.svc.GetAppointment(r.Context(), id)
	if err == nil && !rc.owns(a.CustomerID) {
		err = domain.ErrNotFound
	}
	if err != nil {
		writeFailure(w, err)
		return nil, false
	}
	return a, true
}

func (h *Handler) getAppointment(w http.ResponseWriter, r *http.Request) {
	rc, ok := access(w, r, ScopeReadAny, ScopeRead)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	a, ok := h.readAppointment(w, r, rc, id)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, fromAppointment(a))
}

func (h *Handler) listAppointments(w http.ResponseWriter, r *http.Request) {
	rc, ok := access(w, r, ScopeReadAny, ScopeRead)
	if !ok {
		return
	}
	q := r.URL.Query()
	// A present but empty relatedParty.id is refused rather than read as "every customer".
	customer := q.Get(CustomerFilter)
	if q.Has(CustomerFilter) && customer == "" {
		writeError(w, http.StatusBadRequest, "badRequest", CustomerFilter+" must not be empty")
		return
	}
	if !rc.all {
		// A customer lists its own appointments, the filter may be left out; naming another
		// customer is refused (whether or not that customer has any), not an empty page.
		if customer != "" && domain.CanonicalCustomerID(customer) != rc.owner {
			forbidden(w, ScopeReadAny, "the token does not allow listing another customer's appointments")
			return
		}
		customer = rc.owner
	}
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeBadPaging(w)
		return
	}
	items, total, err := h.svc.ListAppointments(r.Context(), ports.AppointmentFilter{
		OrderID: q.Get("relatedEntity.id"), Status: q.Get("status"), CustomerID: customer, Offset: offset, Limit: limit,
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
	if _, ok := access(w, r, ScopeWorkOrderReadAny, ""); !ok {
		return
	}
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
	if _, ok := access(w, r, ScopeWorkOrderReadAny, ""); !ok {
		return
	}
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
	// Only the operator and the field role move a work order: no customer variant, and the check
	// comes before anything about the request is looked at.
	if _, ok := access(w, r, ScopeWorkOrderUpdateAny, ""); !ok {
		return
	}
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

// namesTechnician reports whether the entries include one with the technician role.
func namesTechnician(parties []refDTO) bool {
	for _, p := range parties {
		if p.Role == roleTechnician {
			return true
		}
	}
	return false
}

// forbidden answers 403 with the scope that would have allowed the call.
func forbidden(w http.ResponseWriter, scope, message string) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="tmf-api", error="insufficient_scope", scope="`+scope+`"`)
	writeError(w, http.StatusForbidden, "forbidden", message)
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
	case errors.Is(err, domain.ErrOrderAlreadyBooked):
		// Its own code: a client can tell this from a lost slot (the BFF answers the customer differently).
		writeError(w, http.StatusConflict, "orderAlreadyBooked", err.Error())
	case errors.Is(err, domain.ErrCustomerErased):
		// Its own code: nobody can be booked for an erased customer, and trying another slot would not help.
		writeError(w, http.StatusConflict, "customerErased", err.Error())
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

// Middleware carries the request's correlation id into its context and logs the request.
// X-Correlation-ID is echoed (or generated when absent); the probe paths are not logged. The
// acting user the audit trigger records is not taken from here: it is the subject of the verified
// token (see Handler.Register), never a header the caller sent.
func Middleware(next http.Handler, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		correlationID := r.Header.Get(rabbitmq.HeaderCorrelationID)
		if correlationID == "" {
			correlationID = uuid.NewString()
		}
		w.Header().Set(rabbitmq.HeaderCorrelationID, correlationID)
		ctx := context.WithValue(r.Context(), rabbitmq.ContextKeyCorrelationID, correlationID)

		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		start := time.Now()
		next.ServeHTTP(rec, r.WithContext(ctx))

		switch r.URL.Path {
		case "/healthz", "/readyz", "/health":
			return
		}
		logger.Info("request", "method", r.Method, "path", r.URL.Path, "status", rec.status,
			"duration_ms", time.Since(start).Milliseconds(), "correlation_id", correlationID)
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
