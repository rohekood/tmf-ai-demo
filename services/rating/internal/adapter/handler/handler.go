// Package handler is the northbound adapters: the REST API (TMF678 appliedCustomerBillingRate,
// read-only, and the TMF635 usage ingest) and the handler of the order-completed event the service consumes.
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
	"tmf/services/rating/internal/core/domain"
	"tmf/services/rating/internal/core/ports"
)

const (
	// ChargePath is the TMF678 appliedCustomerBillingRate collection.
	ChargePath = "/tmf-api/customerBillManagement/v4/appliedCustomerBillingRate"

	// UsagePath is the TMF635 usage collection the usage source posts its records to.
	UsagePath = "/tmf-api/usageManagement/v4/usage"

	// OrderRatingPath is the operator's endpoint to rate a completed order that carries no VAT rate by hand.
	OrderRatingPath = "/tmf-api/rating/v1/orderRating"

	// maxOrderRatingBody bounds the body (an order id and the rates).
	maxOrderRatingBody = 256 << 10

	// maxUsageBody bounds a usage record's body.
	maxUsageBody = 16 << 10

	defaultLimit = 100
	maxLimit     = 500
)

// The scopes the API checks (docs/architecture/API_AUTH.md). ScopeChargeRead is a customer's: it
// needs the customer claim and reaches the charges of the customer's own billing account only (its
// id is the customer id). ScopeChargeReadAny is an operator's or a calling service's (Billing and
// Invoicing reads the charges of the account it bills) and reaches every account.
const (
	ScopeChargeRead    = "charge:read"
	ScopeChargeReadAny = "charge:read:any"
	// ScopeUsageWrite lets a usage source (mediation, an operator) post usage records for any
	// billing account; no customer token may.
	ScopeUsageWrite = "usage:write"
	// ScopeOrderRate lets an operator rate an order by hand (OrderRatingPath); no customer token may.
	ScopeOrderRate = "order:rate"
)

// REST serves the read API and the usage ingest. Every request needs a valid bearer token (a 401 otherwise, also for an
// unknown path) and a read scope (a 403 otherwise, before the query string or the id is read); a
// customer token reaches the charges of its own billing account only, and another customer's
// charge answers the same 404 as an unknown id, so the API does not reveal which ids exist.
type REST struct {
	svc  ports.Rating
	auth apiauth.Authenticator
}

// NewREST returns the REST handler over svc that accepts the tokens auth accepts.
func NewREST(svc ports.Rating, auth apiauth.Authenticator) *REST {
	return &REST{svc: svc, auth: auth}
}

// Register mounts the routes and a JSON 404 for every other path on mux, each behind the token
// check, so no path is reachable without a token (an unknown one is a 401, not a 404).
func (h *REST) Register(mux *http.ServeMux) {
	h.route(mux, "GET "+ChargePath, h.listCharges)
	h.route(mux, "GET "+ChargePath+"/{id}", h.getCharge)
	h.route(mux, "POST "+UsagePath, h.postUsage)
	h.route(mux, "POST "+OrderRatingPath, h.postOrderRating)
	h.route(mux, "/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	})
}

// route mounts fn on pattern behind the token check.
func (h *REST) route(mux *http.ServeMux, pattern string, fn http.HandlerFunc) {
	mux.Handle(pattern, apiauth.Middleware(h.auth)(fn))
}

// reach is what the caller's token lets it touch: every billing account (an operator or a
// service), or only owner, the customer claim: the charge's customer (billingAccount.id in a request is the
// customer id, see ARCHITECTURE.md).
type reach struct {
	all   bool
	owner string
}

// owns reports whether the caller may touch a charge of billingAccountID.
func (r reach) owns(billingAccountID string) bool { return r.all || billingAccountID == r.owner }

// access decides what the caller may read. ok is false when the caller lacks the scope (a 403 was
// written), also for a customer token that carries no customer, which owns nothing.
func access(w http.ResponseWriter, r *http.Request) (reach, bool) {
	p, _ := apiauth.PrincipalFrom(r.Context())
	if p.HasScope(ScopeChargeReadAny) {
		return reach{all: true}, true
	}
	if p.HasScope(ScopeChargeRead) && p.CustomerID != "" {
		return reach{owner: p.CustomerID}, true
	}
	forbidden(w, ScopeChargeRead, "the token does not allow this: it needs the "+ScopeChargeRead+" scope and a customer, or "+ScopeChargeReadAny)
	return reach{}, false
}

// accountFilter resolves the billing account a list is about. An operator names the account itself
// (the use case refuses a missing one). A customer reads its own, the parameter may be left out;
// naming another account is a 403 (whether or not it has charges), and a present but empty value
// is a 400 rather than "everyone".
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
		forbidden(w, ScopeChargeReadAny, "the token does not allow reading another customer's charges")
		return "", false
	}
	return rc.owner, true
}

// forbidden answers 403 with the scope that would have allowed the call.
func forbidden(w http.ResponseWriter, scope, message string) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="tmf-api", error="insufficient_scope", scope="`+scope+`"`)
	writeError(w, http.StatusForbidden, "forbidden", message)
}

func (h *REST) listCharges(w http.ResponseWriter, r *http.Request) {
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
	items, total, err := h.svc.ListCharges(r.Context(), account, offset, limit)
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
	rc, ok := access(w, r)
	if !ok {
		return
	}
	c, err := h.svc.GetCharge(r.Context(), r.PathValue("id"))
	if err == nil && !rc.owns(c.CustomerID) {
		err = domain.ErrNotFound
	}
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromCharge(c))
}

// postUsage rates one usage record: 201 with the charge, 200 with the stored charge when the record
// was rated before (a redelivery changes nothing), 204 when Pricing priced the usage at zero.
func (h *REST) postUsage(w http.ResponseWriter, r *http.Request) {
	p, _ := apiauth.PrincipalFrom(r.Context())
	if !p.HasScope(ScopeUsageWrite) {
		forbidden(w, ScopeUsageWrite, "the token does not allow this: it needs the "+ScopeUsageWrite+" scope")
		return
	}
	var in usageDTO
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxUsageBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "badRequest", "the body is not a usage record")
		return
	}
	rec, err := in.record()
	if err != nil {
		writeFailure(w, err)
		return
	}
	// The audit trigger attributes the write to the calling usage source.
	ctx := context.WithValue(r.Context(), rabbitmq.ContextKeyUserID, p.Subject)
	res, err := h.svc.RateUsage(ctx, rec)
	switch {
	case err != nil:
		writeFailure(w, err)
	case res.Free:
		w.WriteHeader(http.StatusNoContent)
	case res.Created:
		w.Header().Set("Location", ChargePath+"/"+res.Charge.ID)
		writeJSON(w, http.StatusCreated, fromCharge(res.Charge))
	default:
		writeJSON(w, http.StatusOK, fromCharge(res.Charge))
	}
}

// postOrderRating rates a completed order that was dead-lettered for want of a VAT rate. The body
// is the order's id and taxRates, the operator's rate for the recurring price of each named item
// key, and nothing else: a body with any other member (customerId, items, quantities, prices) is a
// 400, so no customer or price is ever taken from the caller. Rating reads the order from Order
// Management (TMF622 productOrder/{id}) and rates that. 201 with the charges it stored, 200 with
// none when a racing consumer rated it first, 400 for rates that do not fit the order, 404 for an
// unknown order, 409 for an order that is not completed or is rated already, 422 for an order that
// still cannot be rated, 501 when Rating has no Order Management, 502 when it cannot be read.
func (h *REST) postOrderRating(w http.ResponseWriter, r *http.Request) {
	p, _ := apiauth.PrincipalFrom(r.Context())
	if !p.HasScope(ScopeOrderRate) {
		forbidden(w, ScopeOrderRate, "the token does not allow this: it needs the "+ScopeOrderRate+" scope")
		return
	}
	var in struct {
		OrderID  string                 `json:"orderId"`
		TaxRates map[string]json.Number `json:"taxRates"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxOrderRatingBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "badRequest", "the body must be {orderId, taxRates} and nothing else: the order is read from Order Management")
		return
	}
	// The audit trigger attributes the write to the operator.
	ctx := context.WithValue(r.Context(), rabbitmq.ContextKeyUserID, p.Subject)
	charges, err := h.svc.RateOrderWithTaxRates(ctx, in.OrderID, in.TaxRates)
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]chargeDTO, len(charges))
	for i, c := range charges {
		out[i] = fromCharge(c)
	}
	status := http.StatusOK
	if len(out) > 0 {
		status = http.StatusCreated
	}
	writeJSON(w, status, out)
}

// writeFailure maps a use case error to its status. Anything unrecognised is a 500 whose cause
// is logged and never sent to the client.
func writeFailure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrInvalidRequest):
		writeError(w, http.StatusBadRequest, "badRequest", "a billingAccount.id of 1-128 characters is required")
	case errors.Is(err, domain.ErrNotFound):
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	case errors.Is(err, domain.ErrOrderNotCompleted):
		writeError(w, http.StatusConflict, "orderNotCompleted", err.Error())
	case errors.Is(err, domain.ErrOrderRated):
		writeError(w, http.StatusConflict, "orderRated", err.Error())
	case errors.Is(err, domain.ErrOrdersDisabled):
		writeError(w, http.StatusNotImplemented, "orderRatingDisabled", err.Error())
	case errors.Is(err, domain.ErrOrdersUnavailable):
		slog.Error("order could not be read", "error", err)
		writeError(w, http.StatusBadGateway, "orderUnavailable", "the order could not be read from Order Management, retry later")
	case errors.Is(err, domain.ErrInvalidRating):
		writeError(w, http.StatusBadRequest, "badRequest", err.Error())
	case errors.Is(err, domain.ErrInvalidEvent):
		writeError(w, http.StatusUnprocessableEntity, "invalidOrder", err.Error())
	case errors.Is(err, domain.ErrInvalidUsage):
		writeError(w, http.StatusBadRequest, "badRequest", err.Error())
	case errors.Is(err, domain.ErrUsageConflict):
		writeError(w, http.StatusConflict, "conflict", err.Error())
	case errors.Is(err, domain.ErrNoUsagePrice):
		writeError(w, http.StatusUnprocessableEntity, "noUsagePrice", "the offering has no price for this usage type")
	case errors.Is(err, domain.ErrPriceUnavailable):
		slog.Error("usage could not be priced", "error", err)
		writeError(w, http.StatusBadGateway, "pricingUnavailable", "the price could not be fetched, retry later")
	case errors.Is(err, domain.ErrNoAccount):
		writeError(w, http.StatusUnprocessableEntity, "noBillingAccount", "the customer has no billing account")
	case errors.Is(err, domain.ErrAccountUnavailable):
		slog.Error("billing account could not be read", "error", err)
		writeError(w, http.StatusBadGateway, "accountUnavailable", "the billing account could not be read, retry later")
	case errors.Is(err, domain.ErrUsageDisabled):
		writeError(w, http.StatusServiceUnavailable, "usageDisabled", err.Error())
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

// cancelledEvent is the part of evt.order.management.cancelled (docs/interfaces/order-management.json)
// the service reads.
type cancelledEvent struct {
	OrderID string `json:"orderId"`
	Result  string `json:"result"`
}

// HandleOrderCancelled handles evt.order.management.cancelled: the charges of the cancelled order
// are reversed. An event that can never be processed (not JSON, an orderId that is no UUID) is
// dead-lettered; any other failure is returned and retried (reversing is idempotent per charge).
func (e *Events) HandleOrderCancelled(ctx context.Context, payload []byte) error {
	var evt cancelledEvent
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	err := e.svc.ReverseOrder(ctx, domain.OrderCancelled{OrderID: evt.OrderID, Result: evt.Result})
	if errors.Is(err, domain.ErrInvalidEvent) {
		return rabbitmq.Permanent(err)
	}
	return err
}

// Middleware carries the request's correlation id into its context and logs it. The API only
// reads, so there is no audit user to carry (the event consumer's writes keep the event's user).
// X-Correlation-ID is echoed (or generated when absent); the probe paths are not logged.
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
