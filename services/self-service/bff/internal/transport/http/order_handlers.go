package http

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"

	"tmf/pkg/paymenttoken"
)

const (
	orderExchange = "ex.domain.market"   // Qualification service exchange
	cartExchange  = "ex.domain.commerce" // Shopping Cart service exchange
	pocvExchange  = "ex.domain.order"    // POCV saga service exchange (UC-03)

	cmdQualEligibilityCheck = "cmd.qual.eligibility.check"
	queryQualSessionGet     = "query.qual.session.get"

	cmdCartItemAdd    = "cmd.cart.item.add"
	cmdCartItemRemove = "cmd.cart.item.remove"
	queryCartGet      = "query.cart.get"

	cmdOrderCheckoutSubmit = "cmd.order.checkout.submit"
	queryPocvSagaGet       = "query.pocv.saga.get"

	qualRPCTimeout = 30 * time.Second
	cartRPCTimeout = 15 * time.Second
	sagaRPCTimeout = 30 * time.Second

	// qualPollInterval is how often CheckQualification re-queries the
	// qualification session while waiting for the async scatter-gather to
	// persist a result.
	qualPollInterval = 300 * time.Millisecond
)

// OrderHandler handles ordering workflow API endpoints
type OrderHandler struct {
	rpcClient RPCClient
	me        *MeHandler // resolves the caller's customer from the verified token
	// precheckOn turns the credit pre-check of the checkout on (CREDIT_PRECHECK_ENABLED). The BFF config defaults it to
	// true; the handler's zero value is off. Off, the checkout makes no credit RPC.
	precheckOn bool
	// capture is the payment provider capture the browser loads (EnablePaymentCapture); nil = none.
	capture *paymentCaptureSettings
}

// NewOrderHandler creates a new OrderHandler
func NewOrderHandler(client RPCClient) *OrderHandler {
	return &OrderHandler{rpcClient: client, me: NewMeHandler(client)}
}

// EnableCreditPrecheck turns the credit pre-check of the checkout on or off (off by default).
func (h *OrderHandler) EnableCreditPrecheck(on bool) { h.precheckOn = on }

// RegisterRoutes registers all ordering routes
func (h *OrderHandler) RegisterRoutes(mux *http.ServeMux) {
	// Qualification routes (UC-01)
	mux.HandleFunc("POST /api/qualification/check", h.CheckQualification)
	mux.HandleFunc("GET /api/qualification/session/{sessionId}", h.GetQualificationSession)

	// Cart routes (UC-02)
	mux.HandleFunc("POST /api/cart/items", h.AddCartItem)
	mux.HandleFunc("GET /api/cart/{cartId}", h.GetCart)
	mux.HandleFunc("DELETE /api/cart/{cartId}/items/{itemId}", h.RemoveCartItem)

	// Checkout/Saga routes (UC-03)
	mux.HandleFunc("POST /api/orders/checkout", h.Checkout)
	mux.HandleFunc("GET /api/orders/saga/{sagaId}", h.GetSagaStatus)

	// The payment capture the checkout page loads (see payment_config.go)
	mux.HandleFunc("GET /api/payment/config", h.PaymentConfig)
}

// --- Qualification Handlers ---

func (h *OrderHandler) CheckQualification(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "Failed to read request body", http.StatusBadRequest)
		return
	}
	defer func() { _ = r.Body.Close() }()

	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "Invalid JSON body", http.StatusBadRequest)
		return
	}

	// The customer is never client-chosen: drop the body value, and add the verified caller's
	// own customer when a token is present (anonymous callers send none).
	delete(payload, "customerId")
	if _, verified := h.me.resolveEmail(r); verified {
		id, found, ok := h.me.resolveCallerCustomerID(w, r)
		if !ok {
			return
		}
		if found {
			payload["customerId"] = id
		}
	}

	// Generate the session ID up front. The qualification service stores its
	// result under this ID. We publish the (fire-and-forget) check command and
	// then poll the session via RPC until the async scatter-gather has
	// persisted a result, presenting a synchronous response to the UI.
	sessionID := uuid.New().String()
	payload["sessionId"] = sessionID

	ctx, cancel := context.WithTimeout(r.Context(), qualRPCTimeout)
	defer cancel()

	if err := h.rpcClient.PublishCommand(ctx, orderExchange, cmdQualEligibilityCheck, payload); err != nil {
		writeRPCFailure(w, "start qualification", err)
		return
	}

	result, err := h.awaitQualificationResult(ctx, sessionID, getHeaders(r))
	if err != nil {
		slog.Error("error awaiting qualification result", "error", err)
		if errors.Is(err, context.DeadlineExceeded) {
			http.Error(w, "Qualification timed out", http.StatusGatewayTimeout)
			return
		}
		writeRPCFailure(w, "check qualification", err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

// qualificationResult mirrors the QualificationResult shape the UI expects from
// POST /api/qualification/check.
type qualificationResult struct {
	SessionID            string          `json:"sessionId"`
	Status               string          `json:"status"`
	QualifiedOffers      json.RawMessage `json:"qualifiedOffers"`
	UnavailabilityReason string          `json:"unavailabilityReason,omitempty"`
}

// awaitQualificationResult polls query.qual.session.get until the qualification
// service has persisted a session for sessionID, then maps it to the response
// the UI expects. The session lookup replies with {"error": ...} until the
// async scatter-gather completes, so an empty status means "not ready yet".
func (h *OrderHandler) awaitQualificationResult(ctx context.Context, sessionID string, headers map[string]any) (*qualificationResult, error) {
	ticker := time.NewTicker(qualPollInterval)
	defer ticker.Stop()

	for {
		respBytes, err := h.rpcClient.CallRPC(ctx, orderExchange, queryQualSessionGet, map[string]string{"sessionId": sessionID}, headers)
		if err != nil {
			return nil, err
		}

		var session struct {
			ID              string          `json:"id"`
			Status          string          `json:"status"`
			QualifiedOffers json.RawMessage `json:"qualifiedOffers"`
		}
		if err := json.Unmarshal(respBytes, &session); err != nil {
			return nil, err
		}

		if session.Status != "" {
			// Normalise a missing/null offers field to an empty array so the UI
			// can safely read qualifiedOffers.length.
			offers := session.QualifiedOffers
			if len(offers) == 0 || string(offers) == "null" {
				offers = json.RawMessage("[]")
			}
			return &qualificationResult{
				SessionID:       session.ID,
				Status:          session.Status,
				QualifiedOffers: offers,
			}, nil
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func (h *OrderHandler) GetQualificationSession(w http.ResponseWriter, r *http.Request) {
	sessionId := r.PathValue("sessionId")
	if sessionId == "" {
		http.Error(w, "Session ID is required", http.StatusBadRequest)
		return
	}

	payload := map[string]string{"sessionId": sessionId}

	ctx, cancel := context.WithTimeout(r.Context(), qualRPCTimeout)
	defer cancel()

	responseBytes, err := h.rpcClient.CallRPC(ctx, orderExchange, queryQualSessionGet, payload, getHeaders(r))
	if err != nil {
		slog.Error("error getting qualification session", "error", err)
		if errors.Is(err, context.DeadlineExceeded) {
			http.Error(w, "Session lookup timed out", http.StatusGatewayTimeout)
			return
		}
		writeRPCFailure(w, "get qualification session", err)
		return
	}

	// The qualification service answers an unknown or expired session with
	// {"error","code":"NOT_FOUND"}; without a code the reply is still a miss (404).
	if writeServiceReply(w, "get qualification session", responseBytes, http.StatusNotFound) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(responseBytes)
}

// --- Cart Handlers ---

func (h *OrderHandler) AddCartItem(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "Failed to read request body", http.StatusBadRequest)
		return
	}
	defer func() { _ = r.Body.Close() }()

	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "Invalid JSON body", http.StatusBadRequest)
		return
	}

	// Ensure cartId is always a non-empty string before forwarding to the cart
	// service. An empty cartId would cause the service to save a cart with ID ""
	// creating a collision shared across all sessions. A missing or non-string
	// cartId value is treated as absent and a new UUID is generated.
	cartID, ok := payload["cartId"].(string)
	existing := ok && cartID != ""
	if !existing {
		cartID = uuid.New().String()
		payload["cartId"] = cartID
	} else if !requireUUID(w, "cartId", cartID) {
		return
	}

	// The cart's customer is the caller's, taken from the verified token: a customerId in the body
	// is ignored when it is absent or the caller's own and refused when it names someone else.
	customerID, ok := h.callerCustomer(w, r)
	if !ok || !bodyCustomerMatches(w, payload, customerID) {
		return
	}
	payload["customerId"] = customerID

	ctx, cancel := context.WithTimeout(r.Context(), cartRPCTimeout)
	defer cancel()

	// An existing cart is the caller's to add to only when it is theirs (or still anonymous): the
	// cart service lets the latest customer win, so this is the only guard against re-owning a cart.
	if existing && !h.cartAddable(ctx, w, getHeaders(r), cartID, customerID) {
		return
	}

	// cmd.cart.item.add is a fire-and-forget command; the cart service processes
	// it asynchronously and does not publish an RPC reply.
	if err := h.rpcClient.PublishCommand(ctx, cartExchange, cmdCartItemAdd, payload); err != nil {
		writeRPCFailure(w, "add cart item", err)
		return
	}

	// Return the cartId so the UI can persist it in localStorage and use it for
	// subsequent cart queries and the checkout flow.
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"cartId": cartID})
}

func (h *OrderHandler) GetCart(w http.ResponseWriter, r *http.Request) {
	cartId := r.PathValue("cartId")
	if cartId == "" {
		http.Error(w, "Cart ID is required", http.StatusBadRequest)
		return
	}
	if !requireUUID(w, "cartId", cartId) {
		return
	}

	// A cart is readable by its owner (or while still anonymous, like cart add); the UUID alone is
	// not a capability. A caller with no customer yet owns nothing.
	callerID, _, ok := h.me.resolveCallerCustomerID(w, r)
	if !ok {
		return
	}

	payload := map[string]string{"cartId": cartId}

	ctx, cancel := context.WithTimeout(r.Context(), cartRPCTimeout)
	defer cancel()

	responseBytes, err := h.rpcClient.CallRPC(ctx, cartExchange, queryCartGet, payload, getHeaders(r))
	if err != nil {
		writeRPCFailure(w, "get cart", err)
		return
	}
	if !cartAccessible(w, responseBytes, callerID) {
		return
	}

	// POCV answers an unknown saga id with {"error":"saga not found"}.
	var reply struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(responseBytes, &reply) == nil && reply.Error == sagaNotFoundError {
		http.Error(w, "Saga not found", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(responseBytes)
}

func (h *OrderHandler) RemoveCartItem(w http.ResponseWriter, r *http.Request) {
	cartId := r.PathValue("cartId")
	itemId := r.PathValue("itemId")

	if cartId == "" || itemId == "" {
		http.Error(w, "Cart ID and Item ID are required", http.StatusBadRequest)
		return
	}
	if !requireUUID(w, "cartId", cartId) || !requireUUID(w, "itemId", itemId) {
		return
	}

	// Only the cart's owner (or anybody while it is anonymous) may remove its items; an unknown
	// cart falls through to the remove, which answers its NOT_FOUND.
	callerID, _, ok := h.me.resolveCallerCustomerID(w, r)
	if !ok {
		return
	}

	payload := map[string]string{
		"cartId": cartId,
		"itemId": itemId,
	}

	ctx, cancel := context.WithTimeout(r.Context(), cartRPCTimeout)
	defer cancel()

	if !h.cartAddable(ctx, w, getHeaders(r), cartId, callerID) {
		return
	}

	// cmd.cart.item.remove is an RPC command: the cart replies once the removal is committed
	// (so the UI's refetch sees it) or with an {"error","code"} envelope, e.g. NOT_FOUND for an
	// unknown cart. A redelivered remove of an already-removed item is answered as a success.
	responseBytes, err := h.rpcClient.CallRPC(ctx, cartExchange, cmdCartItemRemove, payload, getHeaders(r))
	if err == nil {
		err = replyError(responseBytes)
	}
	if err != nil {
		writeRPCFailure(w, "remove cart item", err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// --- Checkout Handlers ---

// sagaNotFoundError is the error text POCV replies with for an unknown saga id.
const sagaNotFoundError = "saga not found"

// checkoutResponse is the 202 response body for POST /api/orders/checkout.
type checkoutResponse struct {
	SagaID string `json:"sagaId"`
	Status string `json:"status"`
	CartID string `json:"cartId"`
}

func (h *OrderHandler) Checkout(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "Failed to read request body", http.StatusBadRequest)
		return
	}
	defer func() { _ = r.Body.Close() }()

	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "Invalid JSON body", http.StatusBadRequest)
		return
	}

	cartID, _ := payload["cartId"].(string)
	if cartID == "" {
		http.Error(w, "cartId is required", http.StatusBadRequest)
		return
	}

	if !requireUUID(w, "cartId", cartID) {
		return
	}

	// An order always has an owner: Order Management's evt.order.management.completed carries the
	// cart's customer to Product Inventory (and Agreement), and a product without one is invisible
	// to /api/me/products. The owner is the caller's customer, resolved from the verified token and
	// never from the body: a body customerId is optional and refused when it names someone else.
	customerID, ok := h.callerCustomer(w, r)
	if !ok || !bodyCustomerMatches(w, payload, customerID) {
		return
	}

	// Generate sagaId on the BFF side so it can be returned immediately and
	// included in the command payload; POCV adopts it as the saga identifier.
	sagaID := uuid.New().String()

	ctx, cancel := context.WithTimeout(r.Context(), sagaRPCTimeout)
	defer cancel()

	// The order is created from the cart, so the cart must carry the customer checking out; an
	// answer has been written when it does not.
	headers := getHeaders(r)
	cart, ok := h.readReply(ctx, w, headers, "read cart", cartExchange, queryCartGet, map[string]string{"cartId": cartID})
	if !ok || !cartBelongsTo(w, cart, customerID) {
		return
	}

	// The customer's payment method (a provider token, never card data), required unless the cart is
	// free; the answer has been written when it is missing or malformed.
	paymentToken, ok := checkoutPaymentMethod(w, payload, cart)
	if !ok {
		return
	}

	// The command is built from an explicit allow-list, never from the client's body: this is the
	// trust boundary of the credit referral. POCV decodes the command case-insensitively, so a
	// deny-list of the exact key "creditReferral" would let "CreditReferral" through and a client
	// could hold an approved order with forged reasons. Only the three fields below are
	// forwarded (POCV reads the cart from the cart service, not from the body); creditReferral is
	// added below, and only from Credit Check's pre-check, paymentMethodToken only once checked above.
	command := map[string]any{"cartId": cartID, "customerId": customerID, "sagaId": sagaID}
	if paymentToken != "" {
		command["paymentMethodToken"] = paymentToken
	}

	// Credit pre-check: an approved checkout reaches the saga as it is, a referred one with its
	// referral (the saga holds the order for review), a declined one never. It has answered the
	// request itself when it refuses.
	if h.precheckOn {
		referral, ok := h.creditPrecheck(ctx, w, headers, cart, customerID, cartID, sagaID)
		if !ok {
			return
		}
		if referral != nil {
			command["creditReferral"] = referral
		}
	}

	// Fire-and-forget: publish the command without waiting for a reply.
	if err := h.rpcClient.PublishCommand(ctx, pocvExchange, cmdOrderCheckoutSubmit, command); err != nil {
		writeRPCFailure(w, "initiate checkout", err)
		return
	}

	// The token is sensitive: only its masked form is ever logged.
	slog.InfoContext(ctx, "checkout submitted", "saga_id", sagaID, "cart_id", cartID, "payment_method", paymenttoken.Mask(paymentToken))

	resp := checkoutResponse{
		SagaID: sagaID,
		Status: "PENDING",
		CartID: cartID,
	}
	// checkoutResponse is three plain strings, so encoding cannot fail; a write
	// error means the client went away and there is nobody left to tell.
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(resp)
}

func (h *OrderHandler) GetSagaStatus(w http.ResponseWriter, r *http.Request) {
	sagaId := r.PathValue("sagaId")
	if sagaId == "" {
		http.Error(w, "Saga ID is required", http.StatusBadRequest)
		return
	}
	// POCV queries the id as a uuid column, so anything else would only make it log an error on
	// every poll; refuse it here before any lookup.
	if !requireUUID(w, "sagaId", sagaId) {
		return
	}

	// A saga is readable by the customer it was started for: its status carries the credit review
	// outcome (failureReason), so the saga id alone is not a capability. Another customer's saga, one
	// whose cart snapshot names no customer and a caller with no customer yet all answer 404, like an
	// unknown id, so the endpoint does not reveal which ids exist.
	// The page polls this every 3 s, so the caller's customer id is reused for a short time.
	callerID, found, ok := h.me.resolveCallerCustomerIDCached(w, r)
	if !ok {
		return
	}
	if !found {
		http.Error(w, "Saga not found", http.StatusNotFound)
		return
	}

	payload := map[string]string{"sagaId": sagaId}

	ctx, cancel := context.WithTimeout(r.Context(), sagaRPCTimeout)
	defer cancel()

	responseBytes, err := h.rpcClient.CallRPC(ctx, pocvExchange, queryPocvSagaGet, payload, getHeaders(r))
	if err != nil {
		writeRPCFailure(w, "get saga status", err)
		return
	}

	// POCV answers an unknown saga id with {"error":"saga not found"}; the customer is on the saga's
	// cart snapshot (payload.customerId).
	var reply struct {
		Error   string `json:"error"`
		Payload struct {
			CustomerID string `json:"customerId"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(responseBytes, &reply); err != nil {
		writeRPCFailure(w, "read saga status", err)
		return
	}
	if reply.Error == sagaNotFoundError || reply.Payload.CustomerID == "" || reply.Payload.CustomerID != callerID {
		http.Error(w, "Saga not found", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(allowListDeclineReasons(responseBytes))
}
