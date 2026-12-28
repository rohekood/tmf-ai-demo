// Package handler is the northbound adapters: the REST API (TMF641 serviceOrder and
// cancelServiceOrder) and the handler of the command the service consumes.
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

	"tmf/pkg/rabbitmq"
	"tmf/services/service-ordering/internal/core/domain"
	"tmf/services/service-ordering/internal/core/ports"
)

const (
	// OrderPath is the TMF641 serviceOrder collection.
	OrderPath = "/tmf-api/serviceOrdering/v4/serviceOrder"
	// CancelPath is the TMF641 cancelServiceOrder collection.
	CancelPath = "/tmf-api/serviceOrdering/v4/cancelServiceOrder"

	maxBodyBytes = 1 << 20
	defaultLimit = 100
	maxLimit     = 500
)

// REST serves the API.
type REST struct{ svc ports.Ordering }

// NewREST returns the REST handler over svc.
func NewREST(svc ports.Ordering) *REST { return &REST{svc: svc} }

// Register mounts the routes and a JSON 404 for every other path on mux.
func (h *REST) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST "+OrderPath, h.createOrder)
	mux.HandleFunc("GET "+OrderPath, h.listOrders)
	mux.HandleFunc("GET "+OrderPath+"/{id}", h.getOrder)
	mux.HandleFunc("PATCH "+OrderPath+"/{id}", h.patchOrder)
	mux.HandleFunc("POST "+CancelPath, h.cancelOrder)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	})
}

// createOrder stores the service order: 201 for a new order (acknowledged), 200 with the stored
// order when the external id already has one.
func (h *REST) createOrder(w http.ResponseWriter, r *http.Request) {
	var in serviceOrderDTO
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

// patchOrder moves the order to the state in the body (inProgress, completed, failed or
// cancelled): 200 with the order, 409 when the state machine does not allow the move.
func (h *REST) patchOrder(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !domain.IsCanonicalUUID(id) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
		return
	}
	var in patchDTO
	if !decodeBody(w, r, &in) {
		return
	}
	o, err := h.svc.Transition(r.Context(), in.toRequest(id))
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromOrder(o))
}

// cancelOrder is the TMF641 CancelServiceOrder: 201 with the cancellation, which also gives back the
// resources an order in progress holds; 409 once the order is completed, failed or cancelled, 404
// for an unknown order.
func (h *REST) cancelOrder(w http.ResponseWriter, r *http.Request) {
	var in cancelDTO
	if !decodeBody(w, r, &in) {
		return
	}
	o, err := h.svc.Transition(r.Context(), in.toRequest())
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, fromCancel(o))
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
		ExternalID: q.Get("externalId"), OrderID: q.Get("orderId"), State: q.Get("state"), Offset: offset, Limit: limit,
	})
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]serviceOrderDTO, len(items))
	for i, o := range items {
		out[i] = fromOrder(o)
	}
	w.Header().Set("X-Total-Count", strconv.FormatInt(total, 10))
	writeJSON(w, http.StatusOK, out)
}

// writeFailure maps a use case error to its status. Anything unrecognised is a 500 whose cause
// is logged and never sent to the client.
func writeFailure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrInvalidRequest):
		writeError(w, http.StatusBadRequest, "invalidBody", err.Error())
	case errors.Is(err, domain.ErrNotFound):
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	case errors.Is(err, domain.ErrInvalidTransition):
		writeError(w, http.StatusConflict, "invalidTransition", err.Error())
	default:
		slog.Error("service order request failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internalError", "internal error")
	}
}

// Events handles the command, the answers of Resource Allocation, the results of Service
// Activation and the product order's cancel.
type Events struct{ svc ports.Ordering }

// NewEvents returns the command handler over svc.
func NewEvents(svc ports.Ordering) *Events { return &Events{svc: svc} }

// HandleCreate handles cmd.service.order.create: the TMF641 ServiceOrder the order decomposition
// commands (the same body as POST serviceOrder). A command that can never be processed (not JSON,
// invalid) is dead-lettered (rabbitmq.Permanent) instead of retried; any other failure is
// returned, so the message is retried (the order is idempotent per external id).
func (e *Events) HandleCreate(ctx context.Context, payload []byte) error {
	var in serviceOrderDTO
	if err := json.Unmarshal(payload, &in); err != nil {
		return rabbitmq.Permanent(err)
	}
	_, _, err := e.svc.CreateOrder(ctx, in.toRequest())
	if errors.Is(err, domain.ErrInvalidRequest) {
		return rabbitmq.Permanent(err)
	}
	return err
}

// resourceAnswer is the part of evt.resource.order.completed and .failed this service reads.
type resourceAnswer struct {
	ResourceOrder struct {
		ExternalID string `json:"externalId"`
		Reason     string `json:"reason"`
	} `json:"resourceOrder"`
}

// HandleResourceCompleted handles evt.resource.order.completed: every item of the resource order
// holds a resource.
func (e *Events) HandleResourceCompleted(ctx context.Context, payload []byte) error {
	return e.handleResource(ctx, payload, domain.RequestCompleted)
}

// HandleResourceFailed handles evt.resource.order.failed: a pool had no free resource.
func (e *Events) HandleResourceFailed(ctx context.Context, payload []byte) error {
	return e.handleResource(ctx, payload, domain.RequestFailed)
}

// handleResource applies the answer to the service order that asked for it. An event that is not
// JSON or names no order can never be processed and is dead-lettered; any other failure is
// returned, so the event is retried (applying an answer is idempotent).
func (e *Events) handleResource(ctx context.Context, payload []byte, state string) error {
	var in resourceAnswer
	if err := json.Unmarshal(payload, &in); err != nil {
		return rabbitmq.Permanent(err)
	}
	err := e.svc.ApplyResourceAnswer(ctx, domain.ResourceAnswer{
		ExternalID: in.ResourceOrder.ExternalID, State: state, Reason: in.ResourceOrder.Reason,
	})
	if errors.Is(err, domain.ErrInvalidRequest) {
		return rabbitmq.Permanent(err)
	}
	return err
}

// activationResult is the part of evt.service.activation.completed and .failed this service reads.
type activationResult struct {
	ServiceActivation struct {
		ExternalID string `json:"externalId"`
		Reason     string `json:"reason"`
	} `json:"serviceActivation"`
}

// HandleActivationCompleted handles evt.service.activation.completed: the item is configured and
// its post-activation test passed.
func (e *Events) HandleActivationCompleted(ctx context.Context, payload []byte) error {
	return e.handleActivation(ctx, payload, domain.ActivationCompleted)
}

// HandleActivationFailed handles evt.service.activation.failed: the network refused the
// configuration or the test failed.
func (e *Events) HandleActivationFailed(ctx context.Context, payload []byte) error {
	return e.handleActivation(ctx, payload, domain.ActivationFailed)
}

// deactivationResult is the part of evt.service.deactivation.completed and .failed this service reads.
type deactivationResult struct {
	ServiceDeactivation struct {
		ExternalID string `json:"externalId"`
		Reason     string `json:"reason"`
	} `json:"serviceDeactivation"`
}

// HandleDeactivationCompleted handles evt.service.deactivation.completed: the service is taken
// down from the network.
func (e *Events) HandleDeactivationCompleted(ctx context.Context, payload []byte) error {
	return e.handleDeactivation(ctx, payload, domain.ActivationCompleted)
}

// HandleDeactivationFailed handles evt.service.deactivation.failed: the network refused.
func (e *Events) HandleDeactivationFailed(ctx context.Context, payload []byte) error {
	return e.handleDeactivation(ctx, payload, domain.ActivationFailed)
}

// handleDeactivation applies the result like an activation's: the deactivation is stored as the
// activation of a delete item. Failures are classified as in handleActivation.
func (e *Events) handleDeactivation(ctx context.Context, payload []byte, state string) error {
	var in deactivationResult
	if err := json.Unmarshal(payload, &in); err != nil {
		return rabbitmq.Permanent(err)
	}
	err := e.svc.ApplyActivationResult(ctx, domain.ActivationResult{
		ExternalID: in.ServiceDeactivation.ExternalID, State: state, Reason: in.ServiceDeactivation.Reason, Deactivation: true,
	})
	if errors.Is(err, domain.ErrInvalidRequest) {
		return rabbitmq.Permanent(err)
	}
	return err
}

// handleActivation applies the result to the service order that asked for it. An event that is not
// JSON or names no activation can never be processed and is dead-lettered; any other failure is
// returned, so the event is retried (applying a result is idempotent).
func (e *Events) handleActivation(ctx context.Context, payload []byte, state string) error {
	var in activationResult
	if err := json.Unmarshal(payload, &in); err != nil {
		return rabbitmq.Permanent(err)
	}
	err := e.svc.ApplyActivationResult(ctx, domain.ActivationResult{
		ExternalID: in.ServiceActivation.ExternalID, State: state, Reason: in.ServiceActivation.Reason,
	})
	if errors.Is(err, domain.ErrInvalidRequest) {
		return rabbitmq.Permanent(err)
	}
	return err
}

// productOrderCancelled is the part of evt.order.management.cancelled this service reads
// (docs/interfaces/order-management.json); customerId and sagaId are not needed.
type productOrderCancelled struct {
	OrderID string `json:"orderId"`
	Result  string `json:"result"`
}

// HandleProductOrderCancelled handles evt.order.management.cancelled: when the product order is
// cancelled (result cancelled or already_cancelled; not_found names no order) the service order
// of it is cancelled too. An event that is not JSON, or says cancelled without naming the order,
// can never be processed and is dead-lettered; any other failure is returned, so the event is
// retried (the cancel is idempotent).
func (e *Events) HandleProductOrderCancelled(ctx context.Context, payload []byte) error {
	var in productOrderCancelled
	if err := json.Unmarshal(payload, &in); err != nil {
		return rabbitmq.Permanent(err)
	}
	if in.Result != domain.ProductCancelResultCancelled && in.Result != domain.ProductCancelResultAlreadyCancelled {
		slog.DebugContext(ctx, "product order cancel event without a cancelled product order, ignored", "orderId", in.OrderID, "result", in.Result)
		return nil
	}
	err := e.svc.CancelForProductOrder(ctx, in.OrderID)
	if errors.Is(err, domain.ErrInvalidRequest) {
		return rabbitmq.Permanent(err)
	}
	return err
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
