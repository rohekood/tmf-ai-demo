// Package handler is the northbound adapter: the REST API (TMF678 customerBill, read-only, and the
// bill run that makes bills) and the probes.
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
	"tmf/services/billing-invoicing/internal/core/domain"
	"tmf/services/billing-invoicing/internal/core/ports"
)

const (
	// BillPath is the TMF678 customerBill collection.
	BillPath = "/tmf-api/customerBillManagement/v4/customerBill"
	// CreditNotePath is the credit notes of ended products (not part of TMF678).
	CreditNotePath = "/tmf-api/customerBillManagement/v4/creditNote"
	// BillRunPath is the bill run, an on-demand operation that is not part of TMF678.
	BillRunPath = "/tmf-api/customerBillManagement/v4/billRun"

	defaultLimit = 100
	maxLimit     = 500
	maxBody      = 4 << 10
)

// REST serves the API.
type REST struct{ svc ports.Invoicing }

// NewREST returns the REST handler over svc.
func NewREST(svc ports.Invoicing) *REST { return &REST{svc: svc} }

// Register mounts the routes and a JSON 404 for every other path on mux.
func (h *REST) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET "+BillPath, h.listBills)
	mux.HandleFunc("GET "+BillPath+"/{id}", h.getBill)
	mux.HandleFunc("GET "+CreditNotePath, h.listCreditNotes)
	mux.HandleFunc("GET "+CreditNotePath+"/{id}", h.getCreditNote)
	mux.HandleFunc("POST "+BillRunPath, h.runBill)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	})
}

type billRunRequest struct {
	BillingAccount struct {
		ID string `json:"id"`
	} `json:"billingAccount"`
	Period string `json:"period"`
}

// runBill triggers the bill run of one billing account: 201 with the bills it created, 200 when the
// period was already billed (the existing bills) or there was nothing to bill.
func (h *REST) runBill(w http.ResponseWriter, r *http.Request) {
	var req billRunRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "badRequest", "the body must be a JSON object with billingAccount.id and optionally period")
		return
	}
	res, err := h.svc.RunBill(r.Context(), req.BillingAccount.ID, req.Period)
	if err != nil {
		writeFailure(w, err)
		return
	}
	status := http.StatusOK
	if res.State == domain.RunCreated {
		status = http.StatusCreated
	}
	writeJSON(w, status, fromRun(req.BillingAccount.ID, res))
}

func (h *REST) listBills(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", "offset must be an integer >= 0 and limit an integer in 1-"+strconv.Itoa(maxLimit))
		return
	}
	items, total, err := h.svc.ListBills(r.Context(), q.Get("billingAccount.id"), offset, limit)
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]billDTO, len(items))
	for i, b := range items {
		out[i] = fromBill(b)
	}
	w.Header().Set("X-Total-Count", strconv.FormatInt(total, 10))
	writeJSON(w, http.StatusOK, out)
}

func (h *REST) getBill(w http.ResponseWriter, r *http.Request) {
	b, err := h.svc.GetBill(r.Context(), r.PathValue("id"))
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromBill(b))
}

func (h *REST) listCreditNotes(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", "offset must be an integer >= 0 and limit an integer in 1-"+strconv.Itoa(maxLimit))
		return
	}
	items, total, err := h.svc.ListCreditNotes(r.Context(), q.Get("billingAccount.id"), offset, limit)
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]creditNoteDTO, len(items))
	for i, c := range items {
		out[i] = fromCreditNote(c)
	}
	w.Header().Set("X-Total-Count", strconv.FormatInt(total, 10))
	writeJSON(w, http.StatusOK, out)
}

func (h *REST) getCreditNote(w http.ResponseWriter, r *http.Request) {
	c, err := h.svc.GetCreditNote(r.Context(), r.PathValue("id"))
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromCreditNote(c))
}

// writeFailure maps a use case error to its status. Anything unrecognised is a 500 whose cause is
// logged and never sent to the client.
func writeFailure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrInvalidRequest):
		writeError(w, http.StatusBadRequest, "badRequest", "a billingAccount.id of 1-128 characters and a period of the form YYYY-MM that has begun are required")
	case errors.Is(err, domain.ErrNotFound):
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	case errors.Is(err, domain.ErrChargesUnavailable):
		slog.Error("the charges could not be read from rating", "error", err)
		writeError(w, http.StatusBadGateway, "chargesUnavailable", "the charges of the billing account could not be read from rating; nothing was billed")
	default:
		slog.Error("invoicing request failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internalError", "internal error")
	}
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
		// The query string (it names the billing account) is not logged: only the path.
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
