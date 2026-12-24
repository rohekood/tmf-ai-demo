package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// The credit pre-check of the checkout (gap-025-credit-check-checkout-precheck; the decision is in
// services/credit-check/docs/ARCHITECTURE.md s.5): before cmd.order.checkout.submit is published
// the BFF reads the facts, asks Credit Check over RPC and lets only an approved checkout through.
// It is not a saga step: the saga contract (docs/design/04_order_capture_saga.md) is unchanged.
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

	// Customer characteristics (customer-management has no credit-history fields beyond the risk
	// score) that carry the facts Credit Check scores. Absent means no record, i.e. zero.
	charDefaults = "creditDefaultsLast24Months"
	charArrears  = "creditArrearsAmount"

	decisionApproved = "approved"
	decisionDeclined = "declined"
	decisionReferred = "referred"
)

// creditCheckRequest is cmd.credit.check.assess (services/credit-check/docs/ARCHITECTURE.md s.2).
// CartID and OrderID only correlate the decision log line with the checkout (ANALYSIS_BROADBAND
// s.6.1); OrderID is the saga id, the only identifier the order-to-be has before the saga runs.
type creditCheckRequest struct {
	CustomerID           string  `json:"customerId"`
	MonthlyAmount        float64 `json:"monthlyAmount"`
	Currency             string  `json:"currency"`
	TenureMonths         int     `json:"tenureMonths"`
	DefaultsLast24Months int     `json:"defaultsLast24Months"`
	ArrearsAmount        float64 `json:"arrearsAmount"`
	CartID               string  `json:"cartId"`
	OrderID              string  `json:"orderId"`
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

// creditPrecheck asks Credit Check whether the checkout may proceed. It reports true when the
// checkout is approved; otherwise it has written the response and the caller must stop.
func (h *OrderHandler) creditPrecheck(ctx context.Context, w http.ResponseWriter, headers map[string]any, cart []byte, customerID, cartID, sagaID string) bool {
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

	customer, ok := h.readReply(ctx, w, headers, "read customer", customerExchange, queryCustomerGet, map[string]string{"id": customerID})
	if !ok {
		return false
	}
	req, err := h.creditRequest(customer, customerID, cartID, sagaID, cartFacts.Amount, cartFacts.Currency)
	if err != nil {
		writeRPCFailure(w, "read customer", err)
		return false
	}

	callCtx, cancel := context.WithTimeout(ctx, creditRPCTimeout)
	defer cancel()
	respBytes, err := h.rpcClient.CallRPC(callCtx, salesExchange, cmdCreditCheckAssess, req, headers)
	if err != nil {
		writeRPCFailure(w, "check credit", err)
		return false
	}
	// A currency without thresholds is a policy refusal, not a fault: the customer is told.
	var envelope struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(respBytes, &envelope) == nil && envelope.Code == codeUnsupportedCurrency {
		writeCreditRefusal(w, http.StatusUnprocessableEntity, creditRejectedBody{
			Error: fmt.Sprintf("Credit check is not available for orders in %s yet, so this order cannot be placed.", cartFacts.Currency),
			Code:  codeCreditCurrencyUnsupported})
		return false
	}
	// An error envelope means Credit Check gave no decision: refuse, as for a timeout.
	if writeServiceReply(w, "check credit", respBytes, http.StatusBadGateway) {
		return false
	}
	var reply creditCheckReply
	if err := json.Unmarshal(respBytes, &reply); err != nil {
		writeBadGateway(w, "check credit", fmt.Errorf("unreadable credit check reply: %w", err))
		return false
	}

	switch reply.Decision {
	case decisionApproved:
		return true
	case decisionDeclined:
		writeCreditRefusal(w, http.StatusUnprocessableEntity, creditRejectedBody{
			Error: "Credit check declined" + reasonSuffix(reply.Reasons) + ".", Decision: decisionDeclined, Reasons: reply.Reasons})
	case decisionReferred:
		writeCreditRefusal(w, http.StatusUnprocessableEntity, creditRejectedBody{
			Error: "Your order is under review and cannot be placed yet" + reasonSuffix(reply.Reasons) + ".", Decision: decisionReferred, Reasons: reply.Reasons})
	default:
		writeBadGateway(w, "check credit", fmt.Errorf("unknown credit decision %q", reply.Decision))
	}
	return false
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

// creditRequest assembles the facts Credit Check scores from the customer reply: the tenure from
// the customer's start date (the creation time when it is unset), defaults and arrears from the
// characteristics named charDefaults and charArrears.
func (h *OrderHandler) creditRequest(customer []byte, customerID, cartID, sagaID string, amount float64, currency string) (creditCheckRequest, error) {
	var c struct {
		ValidForStart   time.Time `json:"validForStart"`
		CreatedAt       time.Time `json:"createdAt"`
		Characteristics []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"characteristics"`
	}
	if err := json.Unmarshal(customer, &c); err != nil {
		return creditCheckRequest{}, err
	}
	start := c.ValidForStart
	if start.IsZero() {
		start = c.CreatedAt
	}
	req := creditCheckRequest{
		CustomerID: customerID, MonthlyAmount: amount, Currency: currency,
		TenureMonths: tenureMonths(start, h.now()), CartID: cartID, OrderID: sagaID,
	}
	for _, ch := range c.Characteristics {
		var err error
		switch ch.Name {
		case charDefaults:
			req.DefaultsLast24Months, err = strconv.Atoi(strings.TrimSpace(ch.Value))
		case charArrears:
			req.ArrearsAmount, err = strconv.ParseFloat(strings.TrimSpace(ch.Value), 64)
		}
		if err != nil {
			return creditCheckRequest{}, fmt.Errorf("customer characteristic %s: %w", ch.Name, err)
		}
	}
	return req, nil
}

// tenureMonths is the number of whole months from start to now; an unset or future start is 0.
func tenureMonths(start, now time.Time) int {
	if start.IsZero() || !start.Before(now) {
		return 0
	}
	months := (now.Year()-start.Year())*12 + int(now.Month()-start.Month())
	if now.Before(start.AddDate(0, months, 0)) {
		months--
	}
	return months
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
