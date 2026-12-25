// Package handler is the northbound adapters: the REST API (TMF678 appliedCustomerBillingRate,
// read-only) and the handler of the order-completed event the service consumes.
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
	"tmf/services/rating/internal/core/domain"
	"tmf/services/rating/internal/core/ports"
)

const (
	// ChargePath is the TMF678 appliedCustomerBillingRate collection.
	ChargePath = "/tmf-api/customerBillManagement/v4/appliedCustomerBillingRate"

	defaultLimit = 100
	maxLimit     = 500
)

// REST serves the read API.
type REST struct{ svc ports.Rating }

// NewREST returns the REST handler over svc.
func NewREST(svc ports.Rating) *REST { return &REST{svc: svc} }

// Register mounts the routes and a JSON 404 for every other path on mux.
func (h *REST) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET "+ChargePath, h.listCharges)
	mux.HandleFunc("GET "+ChargePath+"/{id}", h.getCharge)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	})
}

func (h *REST) listCharges(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", "offset must be an integer >= 0 and limit an integer in 1-"+strconv.Itoa(maxLimit))
		return
	}
	items, total, err := h.svc.ListCharges(r.Context(), q.Get("billingAccount.id"), offset, limit)
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]chargeDTO, len(items))
	for i, c := range items {
		out[i] = fromCharge(c)
	}
	w.Header().Set("X-Total-Count", strconv.FormatInt(total, 10))
	writeJSON(w, http.StatusOK, out)
}

func (h *REST) getCharge(w http.ResponseWriter, r *http.Request) {
	c, err := h.svc.GetCharge(r.Context(), r.PathValue("id"))
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromCharge(c))
}

// writeFailure maps a use case error to its status. Anything unrecognised is a 500 whose cause
// is logged and never sent to the client.
func writeFailure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrInvalidRequest):
		writeError(w, http.StatusBadRequest, "badRequest", "a billingAccount.id of 1-128 characters is required")
	case errors.Is(err, domain.ErrNotFound):
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	default:
		slog.Error("rating request failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internalError", "internal error")
	}
}

// Events handles the order events.
type Events struct{ svc ports.Rating }

// NewEvents returns the event handlers over svc.
func NewEvents(svc ports.Rating) *Events { return &Events{svc: svc} }

// orderEvent is the part of evt.order.management.completed (docs/interfaces/order-management.json)
// the service reads.
type orderEvent struct {
	OrderID    string          `json:"orderId"`
	CustomerID string          `json:"customerId"`
	Items      json.RawMessage `json:"items"`
}

// HandleOrderCompleted handles evt.order.management.completed. An event that can never be
// processed (not JSON, an orderId that is no UUID, an item that cannot be rated) is dead-lettered
// (rabbitmq.Permanent) instead of retried; any other failure is returned, so the message is
// retried and then redelivered (rating is idempotent per order item).
func (e *Events) HandleOrderCompleted(ctx context.Context, payload []byte) error {
	var evt orderEvent
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	err := e.svc.RateOrder(ctx, domain.OrderEvent{OrderID: evt.OrderID, CustomerID: evt.CustomerID, Items: evt.Items})
	if errors.Is(err, domain.ErrInvalidEvent) {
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
