// Package handler is the northbound adapters: the REST API (TMF681 communicationMessage and TMF658
// loyaltyAccount, read-only) and the handlers of the order events the service consumes.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"tmf/pkg/rabbitmq"
	"tmf/services/customer-engagement/internal/core/domain"
	"tmf/services/customer-engagement/internal/core/ports"
)

const (
	// MessagePath is the TMF681 communicationMessage collection.
	MessagePath = "/tmf-api/communicationManagement/v4/communicationMessage"
	// AccountPath is the TMF658 loyaltyAccount collection.
	AccountPath = "/tmf-api/loyaltyManagement/v4/loyaltyAccount"

	// TransactionPath is the TMF658 loyaltyTransaction collection, a customer's points ledger.
	TransactionPath = "/tmf-api/loyaltyManagement/v4/loyaltyTransaction"

	defaultLimit = 100
	maxLimit     = 500
)

// REST serves the two read APIs.
type REST struct{ svc ports.Engagement }

// NewREST returns the REST handler over svc.
func NewREST(svc ports.Engagement) *REST { return &REST{svc: svc} }

// Register mounts the routes and a JSON 404 for every other path on mux.
func (h *REST) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET "+MessagePath, h.listMessages)
	mux.HandleFunc("GET "+MessagePath+"/{id}", h.getMessage)
	mux.HandleFunc("GET "+AccountPath, h.listAccounts)
	mux.HandleFunc("GET "+AccountPath+"/{id}", h.getAccount)
	mux.HandleFunc("GET "+TransactionPath, h.listTransactions)
	mux.HandleFunc("GET "+TransactionPath+"/{id}", h.getTransaction)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	})
}

func (h *REST) listMessages(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", "offset must be an integer >= 0 and limit an integer in 1-"+strconv.Itoa(maxLimit))
		return
	}
	items, total, err := h.svc.ListMessages(r.Context(), q.Get("receiver.id"), offset, limit)
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]messageDTO, len(items))
	for i, m := range items {
		out[i] = fromMessage(m)
	}
	w.Header().Set("X-Total-Count", strconv.FormatInt(total, 10))
	writeJSON(w, http.StatusOK, out)
}

func (h *REST) getMessage(w http.ResponseWriter, r *http.Request) {
	m, err := h.svc.GetMessage(r.Context(), r.PathValue("id"))
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromMessage(m))
}

func (h *REST) listAccounts(w http.ResponseWriter, r *http.Request) {
	items, err := h.svc.ListAccounts(r.Context(), r.URL.Query().Get("relatedParty.id"))
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]accountDTO, len(items))
	for i, a := range items {
		out[i] = fromAccount(a)
	}
	w.Header().Set("X-Total-Count", strconv.Itoa(len(out)))
	writeJSON(w, http.StatusOK, out)
}

func (h *REST) getAccount(w http.ResponseWriter, r *http.Request) {
	a, err := h.svc.GetAccount(r.Context(), r.PathValue("id"))
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromAccount(a))
}

func (h *REST) listTransactions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", "offset must be an integer >= 0 and limit an integer in 1-"+strconv.Itoa(maxLimit))
		return
	}
	items, total, err := h.svc.ListTransactions(r.Context(), q.Get("relatedParty.id"), offset, limit)
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]transactionDTO, len(items))
	for i, t := range items {
		out[i] = fromTransaction(t)
	}
	w.Header().Set("X-Total-Count", strconv.FormatInt(total, 10))
	writeJSON(w, http.StatusOK, out)
}

func (h *REST) getTransaction(w http.ResponseWriter, r *http.Request) {
	t, err := h.svc.GetTransaction(r.Context(), r.PathValue("id"))
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromTransaction(t))
}

// writeFailure maps a use case error to its status. Anything unrecognised is a 500 whose cause
// is logged and never sent to the client.
func writeFailure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrInvalidRequest):
		writeError(w, http.StatusBadRequest, "badRequest",
			"a customer id (receiver.id for messages, relatedParty.id for accounts) of 1-128 characters is required")
	case errors.Is(err, domain.ErrNotFound):
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	default:
		slog.Error("customer engagement request failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internalError", "internal error")
	}
}

// Events handles the order events.
type Events struct{ svc ports.Engagement }

// NewEvents returns the event handlers over svc.
func NewEvents(svc ports.Engagement) *Events { return &Events{svc: svc} }

// orderEvent is the part of the order events (created, completed, held, cancelled, reviewed)
// (docs/interfaces/order-management.json) the service reads.
type orderEvent struct {
	OrderID    string          `json:"orderId"`
	CustomerID string          `json:"customerId"`
	Items      json.RawMessage `json:"items"`
	// Result and Decision are those of evt.order.management.cancelled and .reviewed.
	Result   string `json:"result"`
	Decision string `json:"decision"`
}

// billEvent is the part of evt.bill.issued (docs/interfaces/billing-invoicing.json) the service reads.
type billEvent struct {
	BillID     string `json:"billId"`
	CustomerID string `json:"customerId"`
	Period     string `json:"period"`
	Currency   string `json:"currency"`
	Gross      string `json:"gross"`
	AmountDue  string `json:"amountDue"`
	BillDate   string `json:"billDate"`
}

// HandleBillIssued handles evt.bill.issued. An event that can never be processed (not JSON, a
// billId that is no UUID, a field the notice cannot be built from) is dead-lettered
// (rabbitmq.Permanent); any other failure is returned and retried.
func (e *Events) HandleBillIssued(ctx context.Context, payload []byte) error {
	var evt billEvent
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	err := e.svc.BillIssued(ctx, domain.BillEvent(evt))
	if errors.Is(err, domain.ErrInvalidEvent) {
		return rabbitmq.Permanent(err)
	}
	return err
}

// HandleOrderCreated handles evt.order.management.created.
func (e *Events) HandleOrderCreated(ctx context.Context, payload []byte) error {
	return handle(ctx, payload, e.svc.OrderCreated)
}

// HandleOrderCompleted handles evt.order.management.completed.
func (e *Events) HandleOrderCompleted(ctx context.Context, payload []byte) error {
	return handle(ctx, payload, e.svc.OrderCompleted)
}

// HandleOrderHeld handles evt.order.management.held.
func (e *Events) HandleOrderHeld(ctx context.Context, payload []byte) error {
	return handle(ctx, payload, e.svc.OrderHeld)
}

// HandleOrderCancelled handles evt.order.management.cancelled.
func (e *Events) HandleOrderCancelled(ctx context.Context, payload []byte) error {
	return handle(ctx, payload, e.svc.OrderCancelled)
}

// HandleOrderReviewed handles evt.order.management.reviewed.
func (e *Events) HandleOrderReviewed(ctx context.Context, payload []byte) error {
	return handle(ctx, payload, e.svc.OrderReviewed)
}

// handle decodes the event and runs its use case. An event that can never be processed (not JSON,
// an orderId that is no UUID, prices that are not numbers) is dead-lettered (rabbitmq.Permanent)
// instead of retried; any other failure (a failed Customer Management lookup, a database error) is
// returned, so the consumer retries it three times and then dead-letters it to
// q.customer.engagement.dlq: nothing redelivers it, an operator replays it (every step is
// idempotent per order, so a replay repeats nothing).
func handle(ctx context.Context, payload []byte, fn func(context.Context, domain.OrderEvent) error) error {
	var evt orderEvent
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	err := fn(ctx, domain.OrderEvent{
		OrderID: evt.OrderID, CustomerID: evt.CustomerID, Items: evt.Items, Result: evt.Result, Decision: evt.Decision,
	})
	if errors.Is(err, domain.ErrInvalidEvent) || errors.Is(err, domain.ErrUnclassifiedCustomer) {
		return rabbitmq.Permanent(err)
	}
	return err
}

// Middleware carries the request's identity into its context and logs it. X-Correlation-ID is
// echoed (or generated when absent); the probe paths are not logged.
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
		// The query string (it names the customer) is not logged: only the path.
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
