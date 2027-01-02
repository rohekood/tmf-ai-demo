// Package handler is the northbound adapter: the REST API (TMF678 customerBill, read-only, and the
// bill run that makes bills) and the probes.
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

	"github.com/google/uuid"

	"tmf/pkg/apiauth"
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
	// PaymentAllocationPath allocates the later payments of a billing account to the bills they
	// name, an on-demand operation that is not part of TMF678.
	PaymentAllocationPath = "/tmf-api/customerBillManagement/v4/paymentAllocation"
	// PaymentPath is Account Payment's TMF676 payment collection, the href of an allocated payment.
	PaymentPath = "/tmf-api/paymentManagement/v4/payment"

	defaultLimit = 100
	maxLimit     = 500
	maxBody      = 4 << 10
)

// The scopes the API checks (docs/architecture/API_AUTH.md). ScopeBillRead is a customer's: it needs
// the customer claim and reaches the bills and credit notes of the customer's own billing account
// (its id is the customer id, as in Rating) only. ScopeBillReadAny is an operator's (or a calling
// service's) and reaches every account. ScopeBillRunCreateAny starts a bill run, which makes bills
// and publishes evt.bill.issued: operators only, with no customer variant.
const (
	ScopeBillRead         = "bill:read"
	ScopeBillReadAny      = "bill:read:any"
	ScopeBillRunCreateAny = "billrun:create:any"
)

// REST serves the API. Every request needs a valid bearer token (a 401 otherwise, also for an
// unknown path) and the scope of its operation (a 403 otherwise, before the query string, the id or
// the body is read); a customer token reaches the bills and credit notes of its own billing account
// only, and another customer's record answers the same 404 as an unknown id, so the API does not
// reveal which ids exist. The audit user of what a request changes is the token's subject.
type REST struct {
	svc  ports.Invoicing
	auth apiauth.Authenticator
	// policy sets the paymentDueDate of a bill (its payment terms).
	policy domain.DunningPolicy
}

// NewREST returns the REST handler over svc that accepts the tokens auth accepts.
func NewREST(svc ports.Invoicing, auth apiauth.Authenticator) *REST {
	return &REST{svc: svc, auth: auth, policy: domain.DefaultDunningPolicy()}
}

// WithPaymentTerms sets the policy whose payment terms give the paymentDueDate of a bill (the
// default is domain.DefaultDunningPolicy); it is the policy the dunning uses, so the date the
// customer sees is the date that makes the bill overdue (plus the grace).
func (h *REST) WithPaymentTerms(p domain.DunningPolicy) *REST {
	h.policy = p
	return h
}

// Register mounts the routes and a JSON 404 for every other path on mux, each behind the token
// check, so no path is reachable without a token (an unknown one is a 401, not a 404).
func (h *REST) Register(mux *http.ServeMux) {
	h.route(mux, "GET "+BillPath, h.listBills)
	h.route(mux, "GET "+BillPath+"/{id}", h.getBill)
	h.route(mux, "GET "+CreditNotePath, h.listCreditNotes)
	h.route(mux, "GET "+CreditNotePath+"/{id}", h.getCreditNote)
	h.route(mux, "POST "+BillRunPath, h.runBill)
	h.route(mux, "POST "+PaymentAllocationPath, h.allocatePayments)
	h.route(mux, "/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	})
}

// route mounts fn on pattern behind the token check and the audit identity.
func (h *REST) route(mux *http.ServeMux, pattern string, fn http.HandlerFunc) {
	mux.Handle(pattern, apiauth.Middleware(h.auth)(identity(fn)))
}

// identity puts the authenticated caller on the context as the audit user: the token's subject,
// never a header the caller sent.
func identity(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if p, _ := apiauth.PrincipalFrom(ctx); p.Subject != "" {
			ctx = context.WithValue(ctx, rabbitmq.ContextKeyUserID, p.Subject)
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// reach is what the caller's token lets it touch: every billing account (an operator or a
// service), or only owner, the customer claim (the billing account's id is the customer id).
type reach struct {
	all   bool
	owner string
}

// owns reports whether the caller may touch a record of billingAccountID.
func (r reach) owns(billingAccountID string) bool { return r.all || billingAccountID == r.owner }

// access decides what the caller may read. ok is false when the caller lacks the scope (a 403 was
// written), also for a customer token that carries no customer, which owns nothing.
func access(w http.ResponseWriter, r *http.Request) (reach, bool) {
	p, _ := apiauth.PrincipalFrom(r.Context())
	if p.HasScope(ScopeBillReadAny) {
		return reach{all: true}, true
	}
	if p.HasScope(ScopeBillRead) && p.CustomerID != "" {
		return reach{owner: p.CustomerID}, true
	}
	forbidden(w, ScopeBillRead, "the token does not allow this: it needs the "+ScopeBillRead+" scope and a customer, or "+ScopeBillReadAny)
	return reach{}, false
}

// accountFilter resolves the billing account a list is about. An operator names the account itself
// (the use case refuses a missing one). A customer reads its own, the parameter may be left out;
// naming another account is a 403 (whether or not it has records), and a present but empty value is
// a 400 rather than "everyone".
func accountFilter(w http.ResponseWriter, q url.Values, rc reach) (string, bool) {
	const param = "billingAccount.id"
	value := q.Get(param)
	if rc.all {
		return value, true
	}
	if q.Has(param) && value == "" {
		writeError(w, http.StatusBadRequest, "badRequest", param+" must not be empty")
		return "", false
	}
	if value != "" && value != rc.owner {
		forbidden(w, ScopeBillReadAny, "the token does not allow reading another customer's records")
		return "", false
	}
	return rc.owner, true
}

// forbidden answers 403 with the scope that would have allowed the call.
func forbidden(w http.ResponseWriter, scope, message string) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="tmf-api", error="insufficient_scope", scope="`+scope+`"`)
	writeError(w, http.StatusForbidden, "forbidden", message)
}

// mayRunBills is the gate of the bill run and the payment allocation: the token needs
// ScopeBillRunCreateAny and must carry no customer claim. The scope is an operator's or the
// scheduler's, so a token holding both is an issuer misconfiguration (the scope on a customer-facing
// credential) and is refused (403), never served. It also keeps the token subject, which becomes the
// audit user and the X-User-ID of evt.bill.issued, from ever being a customer.
func mayRunBills(w http.ResponseWriter, r *http.Request) bool {
	p, _ := apiauth.PrincipalFrom(r.Context())
	if !p.HasScope(ScopeBillRunCreateAny) {
		forbidden(w, ScopeBillRunCreateAny, "the token does not allow this: it needs the "+ScopeBillRunCreateAny+" scope")
		return false
	}
	if p.CustomerID != "" {
		forbidden(w, ScopeBillRunCreateAny, "the token does not allow this: "+ScopeBillRunCreateAny+" is for operators and services, not a token issued to a customer")
		return false
	}
	return true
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
	if !mayRunBills(w, r) {
		return
	}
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
	writeJSON(w, status, fromRun(req.BillingAccount.ID, res, h.policy))
}

// allocatePayments allocates the later payments of one billing account to the bills they name (the
// same operation a bill run starts with): operators only, like the bill run, as it changes what bills
// ask.
func (h *REST) allocatePayments(w http.ResponseWriter, r *http.Request) {
	if !mayRunBills(w, r) {
		return
	}
	var req billRunRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || req.Period != "" {
		writeError(w, http.StatusBadRequest, "badRequest", "the body must be a JSON object with billingAccount.id")
		return
	}
	res, err := h.svc.AllocatePayments(r.Context(), req.BillingAccount.ID)
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromAllocationResult(req.BillingAccount.ID, res))
}

func (h *REST) listBills(w http.ResponseWriter, r *http.Request) {
	rc, ok := access(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	account, ok := accountFilter(w, q, rc)
	if !ok {
		return
	}
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", "offset must be an integer >= 0 and limit an integer in 1-"+strconv.Itoa(maxLimit))
		return
	}
	items, total, err := h.svc.ListBills(r.Context(), account, offset, limit)
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]billDTO, len(items))
	for i, b := range items {
		out[i] = fromBill(b, h.policy)
	}
	w.Header().Set("X-Total-Count", strconv.FormatInt(total, 10))
	writeJSON(w, http.StatusOK, out)
}

func (h *REST) getBill(w http.ResponseWriter, r *http.Request) {
	rc, ok := access(w, r)
	if !ok {
		return
	}
	b, err := h.svc.GetBill(r.Context(), r.PathValue("id"))
	if err == nil && !rc.owns(b.BillingAccountID) {
		err = domain.ErrNotFound
	}
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromBill(b, h.policy))
}

func (h *REST) listCreditNotes(w http.ResponseWriter, r *http.Request) {
	rc, ok := access(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	account, ok := accountFilter(w, q, rc)
	if !ok {
		return
	}
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", "offset must be an integer >= 0 and limit an integer in 1-"+strconv.Itoa(maxLimit))
		return
	}
	items, total, err := h.svc.ListCreditNotes(r.Context(), account, offset, limit)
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
	rc, ok := access(w, r)
	if !ok {
		return
	}
	c, err := h.svc.GetCreditNote(r.Context(), r.PathValue("id"))
	if err == nil && !rc.owns(c.BillingAccountID) {
		err = domain.ErrNotFound
	}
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
	case errors.Is(err, domain.ErrPaymentsUnavailable):
		slog.Error("the payments could not be read from account payment", "error", err)
		writeError(w, http.StatusBadGateway, "paymentsUnavailable", "the payments of the billing account could not be read from account payment; nothing was changed")
	default:
		slog.Error("invoicing request failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internalError", "internal error")
	}
}

// Middleware carries the request's correlation id into its context and logs it. Who acts is not
// decided here: the audit user is the token's subject (identity), and X-User-ID is ignored. X-Correlation-ID is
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
