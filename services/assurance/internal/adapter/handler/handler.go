// Package handler is the northbound adapters: the REST API (TMF621 troubleTicket) and the handlers
// of the events the service consumes.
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
	"tmf/services/assurance/internal/core/domain"
	"tmf/services/assurance/internal/core/ports"
)

const (
	// TicketPath is the TMF621 troubleTicket collection.
	TicketPath = "/tmf-api/troubleTicket/v4/troubleTicket"

	// ScopeRead lets a caller list and read tickets, ScopeCreate open one and ScopeUpdate move one
	// through its status machine (resolving it publishes evt.troubleticket.resolved). Tickets are
	// the operators' work queue and carry no customer ownership a customer could be matched on, so
	// every scope is an :any scope: there is no customer variant.
	ScopeRead   = "troubleticket:read:any"
	ScopeCreate = "troubleticket:create:any"
	ScopeUpdate = "troubleticket:update:any"

	maxBodyBytes = 1 << 20
	defaultLimit = 100
	maxLimit     = 500
)

// REST serves the API.
type REST struct {
	svc  ports.Assurance
	auth apiauth.Authenticator
}

// NewREST returns the REST handler over svc that accepts the tokens auth accepts.
func NewREST(svc ports.Assurance, auth apiauth.Authenticator) *REST {
	return &REST{svc: svc, auth: auth}
}

// Register mounts the routes and a JSON 404 for every other path on mux, each behind the token
// check, so no path is reachable without a token (an unknown one is a 401, not a 404). The
// caller's identity (the token's subject, never a header the caller sent) is the audit user of
// what the request changes.
func (h *REST) Register(mux *http.ServeMux) {
	h.route(mux, "POST "+TicketPath, ScopeCreate, h.createTicket)
	h.route(mux, "GET "+TicketPath, ScopeRead, h.listTickets)
	h.route(mux, "GET "+TicketPath+"/{id}", ScopeRead, h.getTicket)
	h.route(mux, "PATCH "+TicketPath+"/{id}", ScopeUpdate, h.patchTicket)
	mux.Handle("/", apiauth.Middleware(h.auth)(identity(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	}))))
}

// route mounts fn on pattern behind the token check, the audit identity and the scope check, in
// that order: a caller without the scope is refused before its path or body is looked at.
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

// createTicket opens a manual ticket: 201 with the acknowledged ticket.
func (h *REST) createTicket(w http.ResponseWriter, r *http.Request) {
	var in troubleTicketDTO
	if !decodeBody(w, r, &in) {
		return
	}
	t, _, err := h.svc.OpenTicket(r.Context(), in.toRequest())
	if err != nil {
		writeFailure(w, err)
		return
	}
	w.Header().Set("Location", TicketPath+"/"+t.ID)
	writeJSON(w, http.StatusCreated, fromTicket(t))
}

// patchTicket moves the ticket to the status in the body (inProgress, resolved, closed or
// cancelled): 200 with the ticket, 409 when the status machine does not allow the move. Resolving
// a ticket publishes evt.troubleticket.resolved, once.
func (h *REST) patchTicket(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !domain.IsCanonicalUUID(id) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
		return
	}
	var in patchDTO
	if !decodeBody(w, r, &in) {
		return
	}
	t, err := h.svc.Transition(r.Context(), in.toRequest(id))
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromTicket(t))
}

func (h *REST) getTicket(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// Tickets are keyed by UUID (the service hands out canonical ones), so any other spelling names
	// nothing: it answers 404 without reaching the database, whose uuid column cast would fail.
	if !domain.IsCanonicalUUID(id) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
		return
	}
	t, err := h.svc.GetTicket(r.Context(), id)
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromTicket(t))
}

func (h *REST) listTickets(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", "offset must be an integer >= 0 and limit an integer in 1-"+strconv.Itoa(maxLimit))
		return
	}
	items, total, err := h.svc.ListTickets(r.Context(), domain.TicketFilter{
		Status: q.Get("status"), Source: q.Get("source"), OrderID: q.Get("orderId"), ServiceOrderID: q.Get("serviceOrderId"),
		CustomerID: q.Get("customerId"), Offset: offset, Limit: limit,
	})
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]troubleTicketDTO, len(items))
	for i, t := range items {
		out[i] = fromTicket(t)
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
		slog.Error("trouble ticket request failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internalError", "internal error")
	}
}

// Events handles the events that open tickets.
type Events struct{ svc ports.Assurance }

// NewEvents returns the event handlers over svc.
func NewEvents(svc ports.Assurance) *Events { return &Events{svc: svc} }

// HandleServiceOrderStateChanged handles evt.service.order.state.changed (docs/interfaces/service-ordering.json):
// a service order that entered the state failed opens a fulfilment fallout ticket; every other state
// is not this service's business. An event that is not JSON, or a failed one without a service order
// id, can never be processed and is dead-lettered (rabbitmq.Permanent); any other failure is
// returned, so the message is retried (opening is idempotent per service order).
func (e *Events) HandleServiceOrderStateChanged(ctx context.Context, payload []byte) error {
	var evt struct {
		ServiceOrder struct {
			ID         string `json:"id"`
			ExternalID string `json:"externalId"`
			OrderID    string `json:"orderId"`
			SagaID     string `json:"sagaId"`
			CustomerID string `json:"customerId"`
			State      string `json:"state"`
			Reason     string `json:"reason"`
		} `json:"serviceOrder"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	so := evt.ServiceOrder
	if so.State != domain.ServiceOrderFailed {
		return nil
	}
	req, err := domain.FailedServiceOrder{
		ID: so.ID, ExternalID: so.ExternalID, OrderID: so.OrderID, SagaID: so.SagaID, CustomerID: so.CustomerID, Reason: so.Reason,
	}.Request()
	return e.open(ctx, req, err)
}

// HandleJeopardyAlert handles evt.service.order.jeopardy.alert.created (docs/interfaces/service-ordering.json,
// a TMF641 ServiceOrderJeopardyAlert): a compensating deactivation failed or was abandoned, so a
// configuration stays on the network, which opens a ticket once per compensation (the alert id). An
// alert of another jeopardyType is not this service's business. A payload that is not JSON, or an
// alert without an id or a service order id, is dead-lettered; any other failure is retried.
func (e *Events) HandleJeopardyAlert(ctx context.Context, payload []byte) error {
	var evt struct {
		Alert struct {
			ID           string `json:"id"`
			JeopardyType string `json:"jeopardyType"`
			Exception    string `json:"exception"`
			Message      string `json:"message"`
			ServiceOrder struct {
				ID string `json:"id"`
			} `json:"serviceOrder"`
			ServiceOrderItemID   string `json:"serviceOrderItemId"`
			ActivationExternalID string `json:"activationExternalId"`
		} `json:"serviceOrderJeopardyAlert"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	a := evt.Alert
	if a.JeopardyType != domain.JeopardyCompensationFailed {
		return nil
	}
	req, err := domain.CompensationAlert{
		ID: a.ID, Exception: a.Exception, Message: a.Message, ServiceOrderID: a.ServiceOrder.ID,
		ServiceOrderItemID: a.ServiceOrderItemID, ActivationExternalID: a.ActivationExternalID,
	}.Request()
	return e.open(ctx, req, err)
}

// HandleOrderHeld handles evt.order.management.held (docs/interfaces/order-management.json): an order
// held for the credit review opens a credit review ticket, once per order. A payload that is not
// JSON, or one without an orderId, is dead-lettered.
func (e *Events) HandleOrderHeld(ctx context.Context, payload []byte) error {
	var evt struct {
		OrderID    string   `json:"orderId"`
		SagaID     string   `json:"sagaId"`
		CustomerID string   `json:"customerId"`
		Reasons    []string `json:"reasons"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	req, err := domain.HeldOrder{OrderID: evt.OrderID, SagaID: evt.SagaID, CustomerID: evt.CustomerID, Reasons: evt.Reasons}.Request()
	return e.open(ctx, req, err)
}

// open opens the ticket of an event whose request was built with err (an invalid event).
func (e *Events) open(ctx context.Context, req domain.TicketRequest, err error) error {
	if err == nil {
		_, _, err = e.svc.OpenTicket(ctx, req)
	}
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
