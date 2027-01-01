// Package handler is the northbound adapters: the REST API (TMF681 communicationMessage and TMF658
// loyaltyAccount, read-only but for the operator's message resend) and the handlers of the order events the service consumes.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"tmf/pkg/apiauth"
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

	// DeadLetterPath is the operator's view of the dead-lettered completed-order events (not a
	// TMF resource: an operations API of this service), with POST .../{orderId}/replay.
	DeadLetterPath = "/engagement-api/v1/completedOrderDeadLetter"

	defaultLimit = 100
	maxLimit     = 500
)

// The scopes the API checks (docs/architecture/API_AUTH.md). A plain scope is a customer's: it needs
// the customer claim and reaches the customer's own messages, loyalty accounts and points ledger
// only. A ...:any scope is an operator's (or a calling service's) and reaches every customer.
const (
	// ScopeMessageRead and ScopeMessageReadAny read the communication messages (TMF681).
	ScopeMessageRead    = "communication:read"
	ScopeMessageReadAny = "communication:read:any"
	// ScopeLoyaltyRead and ScopeLoyaltyReadAny read the loyalty accounts and the points ledger (TMF658).
	ScopeLoyaltyRead    = "loyalty:read"
	ScopeLoyaltyReadAny = "loyalty:read:any"
	// ScopeMessageResendAny re-sends a failed or initial message of any customer through the
	// channel: operators only, there is no customer variant. It is the one write on this API.
	ScopeMessageResendAny = "communication:resend:any"
	// ScopeLoyaltyReplayAny lists the dead-lettered completed-order events and replays an order's
	// points: operators only, no customer variant. The list shows customer ids, so reading it needs
	// the replay scope too (there is no separate read scope).
	ScopeLoyaltyReplayAny = "loyalty:replay:any"
)

// REST serves the read APIs and the operator's resend. Every request needs a valid bearer token (a 401 otherwise, also for an
// unknown path) and the scope of its operation (a 403 otherwise); a customer token reaches its own
// records only, and another customer's record answers the same 404 as an unknown id, so the API
// does not reveal which ids exist. The scope is checked before the query string or the id is read.
type REST struct {
	svc  ports.Engagement
	auth apiauth.Authenticator
}

// NewREST returns the REST handler over svc that accepts the tokens auth accepts.
func NewREST(svc ports.Engagement, auth apiauth.Authenticator) *REST {
	return &REST{svc: svc, auth: auth}
}

// Register mounts the routes and a JSON catch-all for every other request on mux, each behind the
// token check, so no path is reachable without a token. The catch-all answers 405 with Allow for
// a known path called with another method and 404 for an unknown path.
func (h *REST) Register(mux *http.ServeMux) {
	probes := map[string]*http.ServeMux{}
	mount := func(method, path string, fn http.HandlerFunc) {
		h.route(mux, method+" "+path, fn)
		if probes[method] == nil {
			probes[method] = http.NewServeMux()
		}
		probes[method].HandleFunc(path, func(http.ResponseWriter, *http.Request) {})
	}
	mount(http.MethodGet, MessagePath, h.listMessages)
	mount(http.MethodGet, MessagePath+"/{id}", h.getMessage)
	mount(http.MethodPost, MessagePath+"/{id}/resend", h.resendMessage)
	mount(http.MethodGet, DeadLetterPath, h.listDeadLetters)
	mount(http.MethodPost, DeadLetterPath+"/{orderId}/replay", h.replayOrder)
	mount(http.MethodGet, AccountPath, h.listAccounts)
	mount(http.MethodGet, AccountPath+"/{id}", h.getAccount)
	mount(http.MethodGet, TransactionPath, h.listTransactions)
	mount(http.MethodGet, TransactionPath+"/{id}", h.getTransaction)
	h.route(mux, "/", func(w http.ResponseWriter, r *http.Request) {
		if allow := allowedMethods(probes, r.URL); len(allow) > 0 {
			w.Header().Set("Allow", strings.Join(allow, ", "))
			writeError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "this resource does not support "+r.Method)
			return
		}
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	})
}

// allowedMethods lists the methods with a route for u (GET implies HEAD), sorted; empty for an unknown path.
func allowedMethods(probes map[string]*http.ServeMux, u *url.URL) []string {
	var allow []string
	for method, probe := range probes {
		if _, pattern := probe.Handler(&http.Request{Method: method, URL: u}); pattern != "" {
			allow = append(allow, method)
			if method == http.MethodGet {
				allow = append(allow, http.MethodHead)
			}
		}
	}
	sort.Strings(allow)
	return allow
}

// route mounts fn on pattern behind the token check.
func (h *REST) route(mux *http.ServeMux, pattern string, fn http.HandlerFunc) {
	mux.Handle(pattern, apiauth.Middleware(h.auth)(fn))
}

// reach is what the caller's token lets it touch: every customer's records (an operator or a
// service), or only those of owner, the customer claim.
type reach struct {
	all   bool
	owner string
}

// owns reports whether the caller may touch a record of customerID.
func (r reach) owns(customerID string) bool { return r.all || customerID == r.owner }

// access decides what the caller may do. ok is false when the caller lacks the scope (a 403 was
// written), also for a customer token that carries no customer, which owns nothing.
func access(w http.ResponseWriter, r *http.Request, anyScope, ownScope string) (reach, bool) {
	p, _ := apiauth.PrincipalFrom(r.Context())
	if p.HasScope(anyScope) {
		return reach{all: true}, true
	}
	if p.HasScope(ownScope) && p.CustomerID != "" {
		return reach{owner: domain.CanonicalCustomerID(p.CustomerID)}, true
	}
	forbidden(w, ownScope, "the token does not allow this: it needs the "+ownScope+" scope and a customer, or "+anyScope)
	return reach{}, false
}

// customerFilter resolves the customer a list is about from the query parameter param. An
// operator names the customer itself (the use case refuses a missing one). A customer reads its
// own records, the parameter may be left out; naming another customer is a 403 (whether or not
// that customer has any records), a present but empty value is a 400 rather than "everyone", and so
// is a repeated parameter, whatever the order of its values (a customer filters on itself alone).
func customerFilter(w http.ResponseWriter, q url.Values, rc reach, param, anyScope string) (string, bool) {
	value := q.Get(param)
	if rc.all {
		return value, true
	}
	if len(q[param]) > 1 {
		writeError(w, http.StatusBadRequest, "badRequest", param+" must be given once")
		return "", false
	}
	if q.Has(param) && value == "" {
		writeError(w, http.StatusBadRequest, "badRequest", param+" must not be empty")
		return "", false
	}
	if value != "" && domain.CanonicalCustomerID(value) != rc.owner {
		forbidden(w, anyScope, "the token does not allow reading another customer's records")
		return "", false
	}
	return rc.owner, true
}

func (h *REST) listMessages(w http.ResponseWriter, r *http.Request) {
	rc, ok := access(w, r, ScopeMessageReadAny, ScopeMessageRead)
	if !ok {
		return
	}
	q := r.URL.Query()
	customerID, ok := customerFilter(w, q, rc, "receiver.id", ScopeMessageReadAny)
	if !ok {
		return
	}
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", "offset must be an integer >= 0 and limit an integer in 1-"+strconv.Itoa(maxLimit))
		return
	}
	items, total, err := h.svc.ListMessages(r.Context(), customerID, offset, limit)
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
	rc, ok := access(w, r, ScopeMessageReadAny, ScopeMessageRead)
	if !ok {
		return
	}
	m, err := h.svc.GetMessage(r.Context(), r.PathValue("id"))
	if err == nil && !rc.owns(m.CustomerID) {
		err = domain.ErrNotFound
	}
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromMessage(m))
}

// resendMessage is the operator's re-send of a failed or initial message (POST .../{id}/resend, no
// body). Only ScopeMessageResendAny allows it (403 otherwise, checked before the id is read). It answers 200 with the
// message as it is afterwards: completed once sent, and also when it already was completed (the
// repeat sends nothing); 404 for an unknown id, 409 while another resend holds the message, 502
// when the channel refuses it (the message stays failed). The operator's token subject is the
// audit user of the change and is logged with the message id.
func (h *REST) resendMessage(w http.ResponseWriter, r *http.Request) {
	p, _ := apiauth.PrincipalFrom(r.Context())
	if !p.HasScope(ScopeMessageResendAny) {
		forbidden(w, ScopeMessageResendAny, "the token does not allow this: it needs the "+ScopeMessageResendAny+" scope")
		return
	}
	ctx := context.WithValue(r.Context(), rabbitmq.ContextKeyUserID, p.Subject)
	id := r.PathValue("id")
	m, err := h.svc.Resend(ctx, id)
	if err != nil {
		writeFailure(w, err)
		return
	}
	slog.WarnContext(ctx, "message resend requested by an operator", "messageId", id, "actor", p.Subject, "state", m.State)
	writeJSON(w, http.StatusOK, fromMessage(m))
}

// operator answers whether the caller holds the operator scope; if not it writes the 403.
func operator(w http.ResponseWriter, r *http.Request, scope string) (apiauth.Principal, bool) {
	p, _ := apiauth.PrincipalFrom(r.Context())
	if !p.HasScope(scope) {
		forbidden(w, scope, "the token does not allow this: it needs the "+scope+" scope")
		return p, false
	}
	return p, true
}

// listDeadLetters lists the dead-lettered completed events with their reasons (GET, ScopeLoyaltyReplayAny),
// newest first, optionally filtered by state (dead_lettered, accrued) and reason.
func (h *REST) listDeadLetters(w http.ResponseWriter, r *http.Request) {
	if _, ok := operator(w, r, ScopeLoyaltyReplayAny); !ok {
		return
	}
	q := r.URL.Query()
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", "offset must be an integer >= 0 and limit an integer in 1-"+strconv.Itoa(maxLimit))
		return
	}
	items, total, err := h.svc.ListDeadLetters(r.Context(), q.Get("state"), q.Get("reason"), offset, limit)
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]deadLetterDTO, len(items))
	for i, d := range items {
		out[i] = fromDeadLetter(d)
	}
	w.Header().Set("X-Total-Count", strconv.FormatInt(total, 10))
	writeJSON(w, http.StatusOK, out)
}

// replayOrder is the operator's replay of a dead-lettered completed event (POST .../{orderId}/replay,
// no body; ScopeLoyaltyReplayAny, 403 otherwise, checked before the id is read). 200 with the dead
// letter and credited true after crediting the order; 200 with credited false for an order that
// accrued already (a repeat is a no-op); 404 for an order with no dead letter; 409 while another
// replay holds it; 422 with the reason when the order still cannot be credited (an unclassified
// customer, an unknown VAT rate, an invalid order), 502 when the customer lookup failed again.
// The operator's token subject is the audit user of the change and is logged.
func (h *REST) replayOrder(w http.ResponseWriter, r *http.Request) {
	p, ok := operator(w, r, ScopeLoyaltyReplayAny)
	if !ok {
		return
	}
	ctx := context.WithValue(r.Context(), rabbitmq.ContextKeyUserID, p.Subject)
	id := r.PathValue("orderId")
	res, err := h.svc.ReplayCompleted(ctx, id)
	if err != nil {
		slog.WarnContext(ctx, "completed order replay refused", "orderId", id, "actor", p.Subject, "error", err)
		writeFailure(w, err)
		return
	}
	slog.WarnContext(ctx, "completed order replay requested by an operator", "orderId", id, "actor", p.Subject,
		"credited", res.Credited)
	writeJSON(w, http.StatusOK, replayDTO{deadLetterDTO: fromDeadLetter(res.DeadLetter), Credited: res.Credited, Points: res.Points})
}

func (h *REST) listAccounts(w http.ResponseWriter, r *http.Request) {
	rc, ok := access(w, r, ScopeLoyaltyReadAny, ScopeLoyaltyRead)
	if !ok {
		return
	}
	customerID, ok := customerFilter(w, r.URL.Query(), rc, "relatedParty.id", ScopeLoyaltyReadAny)
	if !ok {
		return
	}
	items, err := h.svc.ListAccounts(r.Context(), customerID)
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
	rc, ok := access(w, r, ScopeLoyaltyReadAny, ScopeLoyaltyRead)
	if !ok {
		return
	}
	a, err := h.svc.GetAccount(r.Context(), r.PathValue("id"))
	if err == nil && !rc.owns(a.CustomerID) {
		err = domain.ErrNotFound
	}
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromAccount(a))
}

func (h *REST) listTransactions(w http.ResponseWriter, r *http.Request) {
	rc, ok := access(w, r, ScopeLoyaltyReadAny, ScopeLoyaltyRead)
	if !ok {
		return
	}
	q := r.URL.Query()
	customerID, ok := customerFilter(w, q, rc, "relatedParty.id", ScopeLoyaltyReadAny)
	if !ok {
		return
	}
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", "offset must be an integer >= 0 and limit an integer in 1-"+strconv.Itoa(maxLimit))
		return
	}
	items, total, err := h.svc.ListTransactions(r.Context(), customerID, offset, limit)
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
	rc, ok := access(w, r, ScopeLoyaltyReadAny, ScopeLoyaltyRead)
	if !ok {
		return
	}
	t, err := h.svc.GetTransaction(r.Context(), r.PathValue("id"))
	if err == nil && !rc.owns(t.CustomerID) {
		err = domain.ErrNotFound
	}
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromTransaction(t))
}

// forbidden answers 403 with the scope that would have allowed the call.
func forbidden(w http.ResponseWriter, scope, message string) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="tmf-api", error="insufficient_scope", scope="`+scope+`"`)
	writeError(w, http.StatusForbidden, "forbidden", message)
}

// writeFailure maps a use case error to its status. Anything unrecognised is a 500 whose cause
// is logged and never sent to the client.
func writeFailure(w http.ResponseWriter, err error) {
	var refused *domain.ReplayRefused
	switch {
	case errors.Is(err, domain.ErrInvalidRequest):
		writeError(w, http.StatusBadRequest, "badRequest",
			"a customer id (receiver.id for messages, relatedParty.id for accounts) of 1-128 characters is required")
	case errors.Is(err, domain.ErrNotFound):
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	case errors.Is(err, domain.ErrResendInProgress):
		writeError(w, http.StatusConflict, "conflict", "another resend of the message is in progress")
	case errors.Is(err, domain.ErrReplayInProgress):
		writeError(w, http.StatusConflict, "conflict", "another replay of the order is in progress")
	case errors.As(err, &refused):
		status, code := http.StatusUnprocessableEntity, "replayRefused"
		if refused.Reason == domain.ReasonCustomerLookupFailed {
			status, code = http.StatusBadGateway, "customerLookupFailed"
		}
		writeJSON(w, status, replayRefusedDTO{Code: code, Reason: refused.Reason,
			Message: "the order cannot be credited yet (" + refused.Reason + "): fix the cause, then replay again"})
	case errors.Is(err, domain.ErrSendFailed):
		writeError(w, http.StatusBadGateway, "sendFailed", "the channel refused the message; it stays failed")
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

// appointmentBookedEvent is the part of evt.appointment.booked (ex.domain.workforce, published by
// services/appointment) the service reads.
type appointmentBookedEvent struct {
	Appointment struct {
		ID         string    `json:"id"`
		CustomerID string    `json:"customerId"`
		OrderID    string    `json:"productOrderId"`
		Start      time.Time `json:"startDateTime"`
		End        time.Time `json:"endDateTime"`
	} `json:"appointment"`
}

// workOrderCompletedEvent is the part of evt.workorder.completed the service reads: it names the
// appointment and the order but no customer.
type workOrderCompletedEvent struct {
	WorkOrder struct {
		State         string `json:"state"`
		AppointmentID string `json:"appointmentId"`
		OrderID       string `json:"productOrderId"`
	} `json:"workOrder"`
}

// HandleAppointmentBooked handles evt.appointment.booked. An event that can never be processed (not
// JSON, an appointment id that is no UUID, no real slot) is dead-lettered (rabbitmq.Permanent); any
// other failure is returned and retried.
func (e *Events) HandleAppointmentBooked(ctx context.Context, payload []byte) error {
	var evt appointmentBookedEvent
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	a := evt.Appointment
	return permanentIfInvalid(e.svc.AppointmentBooked(ctx, domain.AppointmentEvent{
		AppointmentID: a.ID, CustomerID: a.CustomerID, OrderID: a.OrderID, Start: a.Start, End: a.End,
	}))
}

// HandleWorkOrderCompleted handles evt.workorder.completed: a work order of an appointment that is
// not completed, or whose appointment id is no UUID, is dead-lettered like the other events that
// can never be processed. A work order with no appointment is none of this service's business and
// is acknowledged (the use case logs it).
func (e *Events) HandleWorkOrderCompleted(ctx context.Context, payload []byte) error {
	var evt workOrderCompletedEvent
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	w := evt.WorkOrder
	if w.State != "completed" {
		return rabbitmq.Permanent(fmt.Errorf("%w: the work order is not completed", domain.ErrInvalidEvent))
	}
	return permanentIfInvalid(e.svc.AppointmentCompleted(ctx, domain.AppointmentEvent{AppointmentID: w.AppointmentID, OrderID: w.OrderID}))
}

func permanentIfInvalid(err error) error {
	if errors.Is(err, domain.ErrInvalidEvent) {
		return rabbitmq.Permanent(err)
	}
	return err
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

// HandleDeadLetter is the consumer's dead-letter hook: it keeps the completed events the consumer
// gave up on (any other routing key, and a payload that is no event or has no replayable order, is
// left to the broker's dead-letter queue alone) so an operator can list and replay them. The
// hook cannot change the outcome, the message is dead-lettered either way: when keeping fails,
// the ids are logged for the operator.
func (e *Events) HandleDeadLetter(ctx context.Context, routingKey string, payload []byte, cause error) {
	if routingKey != rabbitmq.EvtOrderManagementCompleted {
		return
	}
	var evt orderEvent
	if err := json.Unmarshal(payload, &evt); err != nil {
		slog.ErrorContext(ctx, "dead-lettered completed event is not JSON, it cannot be replayed by order id")
		return
	}
	err := e.svc.RecordDeadLetter(ctx, domain.OrderEvent{OrderID: evt.OrderID, CustomerID: evt.CustomerID, Items: evt.Items}, cause)
	if err != nil {
		slog.ErrorContext(ctx, "dead-lettered completed event not kept for replay; it is only in q.customer.engagement.dlq",
			"orderId", evt.OrderID, "customerId", evt.CustomerID, "reason", domain.ReasonOf(cause), "error", err)
	}
}

// handle decodes the event and runs its use case. An event that can never be processed (not JSON,
// an orderId that is no UUID, prices that are not numbers) is dead-lettered (rabbitmq.Permanent)
// instead of retried; any other failure (a failed Customer Management lookup, a database error) is
// returned, so the consumer retries it three times and then dead-letters it to
// q.customer.engagement.dlq: nothing redelivers it, an operator replays it (every step is
// idempotent per order, so a replay repeats nothing). The consumer takes one message at a time, so
// the retries hold up the events behind this one (the Customer Management client's circuit breaker
// bounds that during an outage).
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
