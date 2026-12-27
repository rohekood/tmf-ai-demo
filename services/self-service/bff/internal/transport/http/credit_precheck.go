package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
)

// The credit pre-check of the checkout (gap-025-credit-check-checkout-precheck; the decision is in
// services/credit-check/docs/ARCHITECTURE.md s.5): before cmd.order.checkout.submit is published
// the BFF reads the cart, asks Credit Check over RPC and lets only an approved checkout through.
// It sends the customer id, the amount and the currency; Credit Check looks the customer's credit
// history up itself (gap-025-credit-history-source), so the BFF assembles no credit facts.
// It is not a saga step. An approved checkout goes through unchanged; a declined one is refused; a
// referred one is not refused but passed to the saga with the referral (the reason codes), which
// starts with the order held for review (docs/design/04_order_capture_saga.md s.7,
// gap-025-credit-referral-review): a held order must exist, so the referral reaches order creation
// instead of stopping here.
const (
	salesExchange        = "ex.domain.sales" // Credit Check's exchange (q.credit.rpc)
	cmdCreditCheckAssess = "cmd.credit.check.assess"

	// creditRPCTimeout bounds the wait for Credit Check. A missing answer is a refusal (fail
	// closed): an unscored order must not reach the saga, and a checkout the customer can retry is
	// cheaper than one that commits them without a credit decision.
	creditRPCTimeout = 10 * time.Second

	// defaultCreditCurrency is the currency of an unpriced cart, which has no amount to be in one.
	// Every other currency is sent as the cart has it: Credit Check holds the thresholds per
	// currency and refuses (codeUnsupportedCurrency) one it has none for. The BFF neither converts
	// nor decides which currencies are supported.
	defaultCreditCurrency = "EUR"

	// codeUnsupportedCurrency is Credit Check's envelope code for a currency without thresholds;
	// codeCreditCurrencyUnsupported is the code of the checkout refusal the BFF answers with.
	codeUnsupportedCurrency       = "unsupported_currency"
	codeCreditCurrencyUnsupported = "CREDIT_CURRENCY_UNSUPPORTED"

	decisionApproved = "approved"
	decisionDeclined = "declined"
	decisionReferred = "referred"
)

// creditCheckRequest is cmd.credit.check.assess (services/credit-check/docs/ARCHITECTURE.md s.2).
// It names who is asking and for how much; it carries no credit facts, which Credit Check reads
// from its own credit-history store by CustomerID. CartID and OrderID only correlate the decision
// log line with the checkout (ANALYSIS_BROADBAND s.6.1); OrderID is the saga id, the only
// identifier the order-to-be has before the saga runs.
type creditCheckRequest struct {
	CustomerID    string  `json:"customerId"`
	MonthlyAmount float64 `json:"monthlyAmount"`
	Currency      string  `json:"currency"`
	CartID        string  `json:"cartId"`
	OrderID       string  `json:"orderId"`
}

// creditCheckReply is the answer, or the {"error","code"} envelope when there is no decision.
type creditCheckReply struct {
	Decision string   `json:"decision"`
	Reasons  []string `json:"reasons"`
}

// creditRejectedBody is the body of a refused checkout. error is the text the UI toast shows.
type creditRejectedBody struct {
	Error         string   `json:"error"`
	Code          string   `json:"code,omitempty"`
	CorrelationID string   `json:"correlationId"`
	Decision      string   `json:"decision"`
	Reasons       []string `json:"reasons"`
}

// creditReferral is the referral the BFF adds to cmd.order.checkout.submit for a referred checkout
// (docs/interfaces/saga.json). It can only add a hold: POCV starts the saga with the order held.
type creditReferral struct {
	Reasons []string `json:"reasons"`
}

// creditPrecheck asks Credit Check whether the checkout may proceed. It reports true when the
// checkout may go on to the saga: approved (nil referral) or referred (the referral to pass on, the
// order is held); otherwise it has written the response and the caller must stop.
func (h *OrderHandler) creditPrecheck(ctx context.Context, w http.ResponseWriter, headers map[string]any, cart []byte, customerID, cartID, sagaID string) (*creditReferral, bool) {
	var cartFacts struct {
		Amount   float64 `json:"totalPriceAmount"`
		Currency string  `json:"totalPriceCurrency"`
	}
	_ = json.Unmarshal(cart, &cartFacts) // the checkout has already parsed this reply (cartBelongsTo)
	// The cart service stores the currency as CHAR(3): an unpriced cart answers it blank-padded.
	cartFacts.Currency = strings.TrimSpace(cartFacts.Currency)
	if cartFacts.Currency == "" {
		cartFacts.Currency = defaultCreditCurrency
	}

	req := creditCheckRequest{
		CustomerID: customerID, MonthlyAmount: cartFacts.Amount, Currency: cartFacts.Currency,
		CartID: cartID, OrderID: sagaID,
	}

	callCtx, cancel := context.WithTimeout(ctx, creditRPCTimeout)
	defer cancel()
	respBytes, err := h.rpcClient.CallRPC(callCtx, salesExchange, cmdCreditCheckAssess, req, headers)
	if err != nil {
		writeRPCFailure(w, "check credit", err)
		return nil, false
	}
	// A currency without thresholds is a policy refusal, not a fault: the customer is told.
	var envelope struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(respBytes, &envelope) == nil && envelope.Code == codeUnsupportedCurrency {
		writeCreditRefusal(w, http.StatusUnprocessableEntity, creditRejectedBody{
			Error: fmt.Sprintf("Credit check is not available for orders in %s yet, so this order cannot be placed.", cartFacts.Currency),
			Code:  codeCreditCurrencyUnsupported})
		return nil, false
	}
	// An error envelope means Credit Check gave no decision: refuse, as for a timeout.
	if writeServiceReply(w, "check credit", respBytes, http.StatusBadGateway) {
		return nil, false
	}
	var reply creditCheckReply
	if err := json.Unmarshal(respBytes, &reply); err != nil {
		writeBadGateway(w, "check credit", fmt.Errorf("unreadable credit check reply: %w", err))
		return nil, false
	}

	switch reply.Decision {
	case decisionApproved:
		return nil, true
	case decisionDeclined:
		writeCreditRefusal(w, http.StatusUnprocessableEntity, creditRejectedBody{
			Error: "Credit check declined" + reasonSuffix(reply.Reasons) + ".", Decision: decisionDeclined, Reasons: reply.Reasons})
	case decisionReferred:
		reasons := reply.Reasons
		if reasons == nil {
			reasons = []string{}
		}
		slog.InfoContext(ctx, "credit pre-check referred the checkout; its order will be held for review", "cart_id", cartID, "saga_id", sagaID, "reasons", reasons)
		return &creditReferral{Reasons: reasons}, true
	default:
		writeBadGateway(w, "check credit", fmt.Errorf("unknown credit decision %q", reply.Decision))
	}
	return nil, false
}

// readReply makes an RPC whose reply must be a document: a transport error is a failure and an
// {"error"} envelope is passed through with the status its code maps to (404 without one).
func (h *OrderHandler) readReply(ctx context.Context, w http.ResponseWriter, headers map[string]any, op, exchange, key string, payload any) ([]byte, bool) {
	callCtx, cancel := context.WithTimeout(ctx, cartRPCTimeout)
	defer cancel()
	resp, err := h.rpcClient.CallRPC(callCtx, exchange, key, payload, headers)
	if err != nil {
		writeRPCFailure(w, op, err)
		return nil, false
	}
	if writeServiceReply(w, op, resp, http.StatusNotFound) {
		return nil, false
	}
	return resp, true
}

func reasonSuffix(reasons []string) string {
	if len(reasons) == 0 {
		return ""
	}
	return " (" + strings.Join(reasons, ", ") + ")"
}

// writeCreditRefusal answers a checkout that was refused on credit grounds. The body keeps the
// {error, correlationId} shape the UI toast reads, plus the decision and the reason codes.
func writeCreditRefusal(w http.ResponseWriter, status int, body creditRejectedBody) {
	body.CorrelationID = uuid.New().String()
	if body.Reasons == nil {
		body.Reasons = []string{}
	}
	writeJSON(w, status, body)
}

// writeBadGateway answers a reply from Credit Check that cannot be acted on; the detail is logged,
// never sent.
func writeBadGateway(w http.ResponseWriter, op string, err error) {
	id := uuid.New().String()
	slog.Error("credit check reply unusable", "operation", op, "correlation_id", id, "error", err)
	writeJSON(w, http.StatusBadGateway, rpcFailureBody{Error: "Failed to " + op + ". Reference: " + id, CorrelationID: id})
}

// Refusal codes of a checkout that has no customer to own the order (body field "code").
const (
	codeCartHasNoCustomer = "CART_HAS_NO_CUSTOMER"
	codeCartOtherCustomer = "CART_OF_OTHER_CUSTOMER"
	codeNoCustomer        = "CUSTOMER_NOT_PROVISIONED" // the caller has no customer yet (403)
	codeCustomerMismatch  = "CUSTOMER_MISMATCH"        // the body names a customer other than the caller's (403)
)

// checkoutRefusedBody is the body of a checkout refused because the cart's customer is missing or
// is not the one checking out. error is the text the UI toast shows.
type checkoutRefusedBody struct {
	Error         string `json:"error"`
	Code          string `json:"code"`
	CorrelationID string `json:"correlationId"`
}

// cartBelongsTo reports whether the cart reply names customerID as its customer. When it does not
// (an anonymous cart, or one that belongs to somebody else) it has answered 422 and the caller
// must stop: the order created from the cart would otherwise have no owner or the wrong one.
func cartBelongsTo(w http.ResponseWriter, cart []byte, customerID string) bool {
	var c struct {
		CustomerID string `json:"customerId"`
	}
	if err := json.Unmarshal(cart, &c); err != nil {
		writeRPCFailure(w, "read cart", err)
		return false
	}
	refuse := func(code, msg string) bool {
		writeCheckoutRefusal(w, http.StatusUnprocessableEntity, code, msg)
		return false
	}
	switch c.CustomerID {
	case customerID:
		return true
	case "":
		return refuse(codeCartHasNoCustomer, "This cart has no customer. Add the items again while signed in to your account.")
	default:
		return refuse(codeCartOtherCustomer, "This cart belongs to another customer.")
	}
}

// callerCustomer returns the caller's customer id, resolved from the verified token. When it
// cannot be (no verified email 401, an RPC failure, an ambiguous match 409) or the caller has no
// customer yet (403) it has answered and the caller must stop.
func (h *OrderHandler) callerCustomer(w http.ResponseWriter, r *http.Request) (string, bool) {
	id, found, ok := h.me.resolveCallerCustomerID(w, r)
	if !ok {
		return "", false
	}
	if !found {
		writeCheckoutRefusal(w, http.StatusForbidden, codeNoCustomer, "Complete your profile before ordering.")
		return "", false
	}
	return id, true
}

// bodyCustomerMatches accepts a body whose customerId is absent, empty or the caller's own; a
// customerId naming anyone else has been answered 403 and the caller must stop.
func bodyCustomerMatches(w http.ResponseWriter, payload map[string]any, customerID string) bool {
	if v, present := payload["customerId"]; present && v != nil && v != "" && v != customerID {
		writeCheckoutRefusal(w, http.StatusForbidden, codeCustomerMismatch, "The customer does not match the signed-in account.")
		return false
	}
	return true
}

// cartAddable reports whether items may be added to (or removed from) cartID for customerID: a cart that does not
// exist yet (the cart service replies NOT_FOUND) or is anonymous or the caller's own. Another
// customer's cart is refused 422 and any other failure answered; the caller must then stop.
func (h *OrderHandler) cartAddable(ctx context.Context, w http.ResponseWriter, headers map[string]any, cartID, customerID string) bool {
	resp, err := h.rpcClient.CallRPC(ctx, cartExchange, queryCartGet, map[string]string{"cartId": cartID}, headers)
	if err == nil {
		err = replyError(resp)
	}
	var reply *rpcReplyError
	if errors.As(err, &reply) && reply.code == "NOT_FOUND" {
		return true
	}
	if err != nil {
		writeRPCFailure(w, "read cart", err)
		return false
	}
	return cartAccessible(w, resp, customerID)
}

// cartAccessible reports whether a cart reply may be shown to customerID: it is theirs or still
// anonymous (or is an error envelope, which carries no customer). Another customer's cart is
// answered 422 and the caller must stop.
func cartAccessible(w http.ResponseWriter, cart []byte, customerID string) bool {
	var c struct {
		CustomerID string `json:"customerId"`
	}
	if err := json.Unmarshal(cart, &c); err != nil {
		writeRPCFailure(w, "read cart", err)
		return false
	}
	if c.CustomerID != "" && c.CustomerID != customerID {
		writeCheckoutRefusal(w, http.StatusUnprocessableEntity, codeCartOtherCustomer, "This cart belongs to another customer.")
		return false
	}
	return true
}

// requireUUID answers 400 unless value is a UUID: ids are generated as UUIDs, so anything else
// cannot name a cart and would only fail downstream (as a 504).
func requireUUID(w http.ResponseWriter, name, value string) bool {
	if _, err := uuid.Parse(value); err != nil {
		writeBadRequest(w, name+" must be a UUID")
		return false
	}
	return true
}

func writeCheckoutRefusal(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, checkoutRefusedBody{Error: msg, Code: code, CorrelationID: uuid.New().String()})
}
