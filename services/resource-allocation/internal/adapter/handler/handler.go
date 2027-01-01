// Package handler is the northbound adapters: the REST API (TMF652 resourceOrder and
// cancelResourceOrder, TMF634 resourceSpecification, the pools of TMF685 with their administration) and the handlers
// of the commands the service consumes.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"tmf/pkg/apiauth"
	"tmf/pkg/rabbitmq"
	"tmf/services/resource-allocation/internal/core/domain"
	"tmf/services/resource-allocation/internal/core/ports"
)

const (
	// OrderPath is the TMF652 resourceOrder collection.
	OrderPath = "/tmf-api/resourceOrderingManagement/v4/resourceOrder"
	// CancelPath is the TMF652 cancelResourceOrder collection.
	CancelPath = "/tmf-api/resourceOrderingManagement/v4/cancelResourceOrder"
	// SpecificationPath is the TMF634 resourceSpecification collection.
	SpecificationPath = "/tmf-api/resourceCatalogManagement/v4/resourceSpecification"
	// PoolPath is the pool collection (resource pool management, TMF685).
	PoolPath = "/tmf-api/resourcePoolManagement/v1/pool"

	// The scopes of the API (docs/architecture/API_AUTH.md). There is no customer variant: the
	// pools, their resources and the orders belong to the network and to fulfilment, not to a
	// customer, so every scope is an :any scope. ScopeOrderCreate and ScopeOrderCancel are the
	// fulfilment service identity's (and operators'); the reads are operators'. ScopePoolManage
	// adds and retires pool resources, an operator-only administration that no service credential
	// (the fulfilment identity included) should hold; the administration list of the resources
	// (GET .../pool/{id}/resource) is an operator's read, ScopePoolRead, which no service holds.
	ScopeOrderRead   = "resourceorder:read:any"
	ScopeOrderCreate = "resourceorder:create:any"
	ScopeOrderCancel = "resourceorder:cancel:any"
	ScopeCatalogRead = "resourcespecification:read:any"
	ScopePoolRead    = "resourcepool:read:any"
	ScopePoolManage  = "resourcepool:manage:any"

	maxBodyBytes = 1 << 20
	defaultLimit = 100
	maxLimit     = 500
)

// REST serves the API.
type REST struct {
	svc  ports.Allocation
	auth apiauth.Authenticator
}

// NewREST returns the REST handler over svc that accepts the tokens auth accepts.
func NewREST(svc ports.Allocation, auth apiauth.Authenticator) *REST {
	return &REST{svc: svc, auth: auth}
}

// Register mounts the routes and a JSON 404 for every other path on mux, each behind the token
// check, so no path is reachable without a token (an unknown one is a 401, not a 404). The
// caller's identity (the token's subject, never a header the caller sent) is the audit user of
// what the request changes. A caller without the route's scope is refused (403) before its path,
// query string or body is looked at.
func (h *REST) Register(mux *http.ServeMux) {
	h.route(mux, "POST "+OrderPath, ScopeOrderCreate, h.createOrder)
	h.route(mux, "GET "+OrderPath, ScopeOrderRead, h.listOrders)
	h.route(mux, "GET "+OrderPath+"/{id}", ScopeOrderRead, h.getOrder)
	h.route(mux, "POST "+CancelPath, ScopeOrderCancel, h.cancelOrder)
	h.route(mux, "GET "+SpecificationPath, ScopeCatalogRead, h.listSpecifications)
	h.route(mux, "GET "+SpecificationPath+"/{id}", ScopeCatalogRead, h.getSpecification)
	h.route(mux, "GET "+PoolPath, ScopePoolRead, h.listPools)
	h.route(mux, "GET "+PoolPath+"/{id}", ScopePoolRead, h.getPool)
	h.route(mux, "GET "+PoolPath+"/{id}/resource", ScopePoolRead, h.listPoolResources)
	h.route(mux, "POST "+PoolPath+"/{id}/resource", ScopePoolManage, h.addPoolResource)
	h.route(mux, "POST "+PoolPath+"/{id}/resource/{resourceId}/retire", ScopePoolManage, h.retirePoolResource)
	mux.Handle("/", apiauth.Middleware(h.auth)(identity(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	}))))
}

// route mounts fn on pattern behind the token check, the audit identity and the scope check, in
// that order.
func (h *REST) route(mux *http.ServeMux, pattern, scope string, fn http.HandlerFunc) {
	mux.Handle(pattern, apiauth.Middleware(h.auth)(identity(requireScope(scope, fn))))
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

// requireScope answers 403 insufficient_scope unless the token holds scope.
func requireScope(scope string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if p, _ := apiauth.PrincipalFrom(r.Context()); !p.HasScope(scope) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="tmf-api", error="insufficient_scope", scope="`+scope+`"`)
			writeError(w, http.StatusForbidden, "forbidden", "the token does not allow this: it needs the "+scope+" scope")
			return
		}
		next(w, r)
	}
}

// createOrder allocates the resources: 201 for a new order, completed or failed (the pool had no
// free resource), 200 with the stored order when the external id already has one.
func (h *REST) createOrder(w http.ResponseWriter, r *http.Request) {
	var in resourceOrderDTO
	if !decodeBody(w, r, &in) {
		return
	}
	o, created, err := h.svc.CreateOrder(r.Context(), in.toRequest())
	if err != nil {
		writeFailure(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
		w.Header().Set("Location", OrderPath+"/"+o.ID)
	}
	writeJSON(w, status, fromOrder(o))
}

func (h *REST) cancelOrder(w http.ResponseWriter, r *http.Request) {
	var in cancelDTO
	if !decodeBody(w, r, &in) {
		return
	}
	req := in.toRequest()
	o, err := h.svc.CancelOrder(r.Context(), req)
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, fromCancel(o, req.Items))
}

func (h *REST) getOrder(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// Orders are keyed by UUID (the service hands out canonical ones), so any other spelling names
	// nothing: it answers 404 without reaching the database, whose uuid column cast would fail.
	if !domain.IsCanonicalUUID(id) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
		return
	}
	o, err := h.svc.GetOrder(r.Context(), id)
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromOrder(o))
}

func (h *REST) listOrders(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", "offset must be an integer >= 0 and limit an integer in 1-"+strconv.Itoa(maxLimit))
		return
	}
	items, total, err := h.svc.ListOrders(r.Context(), domain.OrderFilter{
		ExternalID: q.Get("externalId"), State: q.Get("state"), Offset: offset, Limit: limit,
	})
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]resourceOrderDTO, len(items))
	for i, o := range items {
		out[i] = fromOrder(o)
	}
	w.Header().Set("X-Total-Count", strconv.FormatInt(total, 10))
	writeJSON(w, http.StatusOK, out)
}

func (h *REST) listSpecifications(w http.ResponseWriter, r *http.Request) {
	items, err := h.svc.ListSpecifications(r.Context())
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]specificationDTO, len(items))
	for i, s := range items {
		out[i] = fromSpecification(s)
	}
	w.Header().Set("X-Total-Count", strconv.Itoa(len(out)))
	writeJSON(w, http.StatusOK, out)
}

func (h *REST) getSpecification(w http.ResponseWriter, r *http.Request) {
	s, err := h.svc.GetSpecification(r.Context(), r.PathValue("id"))
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromSpecification(s))
}

func (h *REST) listPools(w http.ResponseWriter, r *http.Request) {
	items, err := h.svc.ListPools(r.Context())
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]poolDTO, len(items))
	for i, p := range items {
		out[i] = fromPool(p)
	}
	w.Header().Set("X-Total-Count", strconv.Itoa(len(out)))
	writeJSON(w, http.StatusOK, out)
}

func (h *REST) getPool(w http.ResponseWriter, r *http.Request) {
	p, err := h.svc.GetPool(r.Context(), r.PathValue("id"))
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromPool(p))
}

func (h *REST) listPoolResources(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", "offset must be an integer >= 0 and limit an integer in 1-"+strconv.Itoa(maxLimit))
		return
	}
	items, total, err := h.svc.ListPoolResources(r.Context(), r.PathValue("id"), domain.PoolResourceFilter{State: q.Get("state"), Offset: offset, Limit: limit})
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]poolResourceDTO, len(items))
	for i, it := range items {
		out[i] = fromPoolResource(it)
	}
	w.Header().Set("X-Total-Count", strconv.FormatInt(total, 10))
	writeJSON(w, http.StatusOK, out)
}

// addPoolResource puts a resource (body: {"name": "<port name, VLAN id or ONT serial>"}) in the
// pool: 201, 409 when the pool has it in service already, 404 for an unknown pool.
func (h *REST) addPoolResource(w http.ResponseWriter, r *http.Request) {
	var in poolResourceDTO
	if !decodeBody(w, r, &in) {
		return
	}
	res, err := h.svc.AddPoolResource(r.Context(), r.PathValue("id"), in.Name)
	if err != nil {
		writeFailure(w, err)
		return
	}
	dto := fromPoolResource(res)
	w.Header().Set("Location", dto.Href)
	writeJSON(w, http.StatusCreated, dto)
}

// retirePoolResource takes the resource out of service: 200 with the resource, also when it was
// retired already.
func (h *REST) retirePoolResource(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("resourceId")
	if !domain.IsCanonicalUUID(id) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
		return
	}
	res, err := h.svc.RetirePoolResource(r.Context(), r.PathValue("id"), id)
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromPoolResource(res))
}

// retryAfterSeconds is the Retry-After of a 503 for a contended allocation.
const retryAfterSeconds = "1"

// inventoryRetryAfterSeconds is the Retry-After of a 504 for an inventory that did not answer. The
// inventory already took its whole per-call deadline (10 s by default, usecase.DefaultInventoryTimeout),
// so an immediate retry would most likely meet the same unresponsive provider and hold another
// database transaction open for as long: the caller is asked to wait about one deadline.
const inventoryRetryAfterSeconds = "10"

// writeFailure maps a use case error to its status. Anything unrecognised is a 500 whose cause
// is logged and never sent to the client.
func writeFailure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrInvalidRequest):
		writeError(w, http.StatusBadRequest, "invalidBody", err.Error())
	case errors.Is(err, domain.ErrNotFound):
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	case errors.Is(err, domain.ErrConflict):
		writeError(w, http.StatusConflict, "conflict", err.Error())
	case errors.Is(err, domain.ErrNotSupported):
		writeError(w, http.StatusNotImplemented, "notSupported", err.Error())
	case errors.Is(err, domain.ErrAllocationContended):
		// Not a failure of the request: concurrent allocations kept the pool busy for the whole
		// budget. The same request can be sent again (it is idempotent per externalId).
		slog.Warn("resource allocation contended", "error", err)
		w.Header().Set("Retry-After", retryAfterSeconds)
		writeError(w, http.StatusServiceUnavailable, "contended", "the resource pool is busy, retry the request")
	case errors.Is(err, domain.ErrInventoryUnavailable):
		// The network inventory did not answer within its per-call deadline: transient, and no
		// verdict on the pool. The request is idempotent per externalId, so it can be repeated.
		slog.Warn("network inventory did not answer", "error", err)
		w.Header().Set("Retry-After", inventoryRetryAfterSeconds)
		writeError(w, http.StatusGatewayTimeout, "inventoryTimeout", "the network inventory did not answer in time, retry the request")
	default:
		slog.Error("resource allocation request failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internalError", "internal error")
	}
}

// Events handles the commands.
type Events struct{ svc ports.Allocation }

// NewEvents returns the command handlers over svc.
func NewEvents(svc ports.Allocation) *Events { return &Events{svc: svc} }

// HandleCreate handles cmd.resource.order.create: a TMF652 ResourceOrder (externalId and
// orderItem[].resource.resourceSpecification.id are read). The outcome is not an error: an
// order the pools could not serve is stored as failed and answered with evt.resource.order.failed.
// A command that can never be processed (not JSON, invalid, an unknown specification) is
// dead-lettered (rabbitmq.Permanent) instead of retried; any other failure is returned, so the
// message is retried (the order is idempotent per external id).
func (e *Events) HandleCreate(ctx context.Context, payload []byte) error {
	var in resourceOrderDTO
	if err := json.Unmarshal(payload, &in); err != nil {
		return rabbitmq.Permanent(err)
	}
	_, _, err := e.svc.CreateOrder(ctx, in.toRequest())
	return permanentIfInvalid(err)
}

// HandleCancel handles cmd.resource.order.cancel: a TMF652 CancelResourceOrder naming the order
// by resourceOrder.id or resourceOrder.externalId. A cancellation of an order that does not exist
// is logged and dropped: no resource is held for it, and a retry would not create one.
func (e *Events) HandleCancel(ctx context.Context, payload []byte) error {
	var in cancelDTO
	if err := json.Unmarshal(payload, &in); err != nil {
		return rabbitmq.Permanent(err)
	}
	_, err := e.svc.CancelOrder(ctx, in.toRequest())
	if errors.Is(err, domain.ErrNotFound) {
		slog.WarnContext(ctx, "cancellation of an unknown resource order dropped",
			"orderId", in.ResourceOrder.ID, "externalId", in.ResourceOrder.ExternalID)
		return nil
	}
	return permanentIfInvalid(err)
}

func permanentIfInvalid(err error) error {
	if errors.Is(err, domain.ErrInvalidRequest) {
		return rabbitmq.Permanent(err)
	}
	return err
}

// Middleware carries the request's correlation id into its context and logs the request.
// X-Correlation-ID is echoed (or generated when absent). Who acts is not decided here: the audit
// user is the token's subject (identity), and X-User-ID is ignored. The probe paths are not logged.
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
