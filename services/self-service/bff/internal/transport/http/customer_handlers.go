package http

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"time"

	"tmf/pkg/rabbitmq"
)

const (
	// Customer Management RabbitMQ topics
	customerExchange          = "tmf.customer"
	cmdCustomerOnboard        = "cmd.customer.onboard"
	cmdCustomerUpdate         = "cmd.customer.update"
	cmdCustomerDelete         = "cmd.customer.delete"
	queryCustomerGet          = "query.customer.get"
	queryCustomerSearch       = "query.customer.search"
	cmdCustomerLogInteraction = "cmd.customer.interaction.log"

	customerRPCTimeout = 10 * time.Second
)

// Handler handles Customer Management API endpoints
type Handler struct {
	rpcClient      RPCClient
	partyHandler   *PartyHandler
	catalogHandler *CatalogHandler
	orderHandler   *OrderHandler
	meHandler      *MeHandler
	productHandler *ProductHandler
	meOrderHandler *MeOrderHandler
	appointment    *MeAppointmentHandler
	recommendation *RecommendationHandler
	engagement     *EngagementHandler
	hub            *Hub
}

// NewHandler creates a new Handler
func NewHandler(client RPCClient, hub *Hub) *Handler {
	meOrders := NewMeOrderHandler(client)
	return &Handler{
		rpcClient:      client,
		partyHandler:   NewPartyHandler(client),
		catalogHandler: NewCatalogHandler(client),
		orderHandler:   NewOrderHandler(client),
		meHandler:      NewMeHandler(client),
		productHandler: NewProductHandler(client),
		meOrderHandler: meOrders,
		appointment:    NewMeAppointmentHandler(meOrders),
		recommendation: NewRecommendationHandler(client),
		engagement:     NewEngagementHandler(client),
		hub:            hub,
	}
}

// EnableCreditPrecheck turns the credit pre-check of the checkout on or off (off by default).
func (h *Handler) EnableCreditPrecheck(on bool) { h.orderHandler.EnableCreditPrecheck(on) }

// EnablePaymentCapture sets the payment provider capture the checkout page loads: GET
// /api/payment/config tells the browser the provider and its publishable key.
func (h *Handler) EnablePaymentCapture(provider, publishableKey string) {
	h.orderHandler.EnablePaymentCapture(provider, publishableKey)
}

// EnableProductInventory points /api/me/products at Product Inventory's base URL; empty keeps the
// routes off.
func (h *Handler) EnableProductInventory(baseURL string) { h.productHandler.Enable(baseURL) }

// SetProductInventoryTokenSource sets the service credential the BFF presents to Product Inventory
// (used by /api/me/products[/{id}]).
func (h *Handler) SetProductInventoryTokenSource(ts TokenSource) { h.productHandler.SetTokenSource(ts) }

// EnableProductTermination points POST /api/me/products/{id}/terminate at Order Management's base
// URL; empty keeps the route off. It needs EnableProductInventory too (the ownership check).
func (h *Handler) EnableProductTermination(orderManagementURL string) {
	h.productHandler.EnableTermination(orderManagementURL)
}

// SetProductTerminationTokenSource sets the service credential the BFF presents to Order
// Management to end the caller's product (scope order:create:any).
func (h *Handler) SetProductTerminationTokenSource(ts TokenSource) {
	h.productHandler.SetTerminationTokenSource(ts)
}

// EnableOrderManagement points /api/me/orders/{id} at Order Management's base URL; empty keeps the
// route off.
func (h *Handler) EnableOrderManagement(baseURL string) { h.meOrderHandler.Enable(baseURL) }

// SetOrderManagementTokenSource sets the service credential the BFF presents to Order Management
// (used by /api/me/orders/{id} and by the appointment routes' ownership check).
func (h *Handler) SetOrderManagementTokenSource(ts TokenSource) { h.meOrderHandler.SetTokenSource(ts) }

// SetOrderCancelTokenSource sets the service credential the BFF presents to Order Management to
// cancel the caller's order (scope order:cancel:any, used by POST /api/me/orders/{id}/cancel).
func (h *Handler) SetOrderCancelTokenSource(ts TokenSource) {
	h.meOrderHandler.SetCancelTokenSource(ts)
}

// SetAppointmentTokenSource sets the service credential the BFF presents to Appointment Management
// (the scopes appointment:read:any, appointment:create:any and appointment:update:any).
func (h *Handler) SetAppointmentTokenSource(ts TokenSource) { h.appointment.SetTokenSource(ts) }

// EnableAppointment points /api/me/orders/{id}/appointment at Appointment Management's base URL;
// empty keeps the routes off (they also need Order Management, see EnableOrderManagement).
func (h *Handler) EnableAppointment(baseURL string) { h.appointment.Enable(baseURL) }

// EnableRecommendation points GET /api/me/recommendations at the Recommendation service's base URL;
// empty keeps the route off.
func (h *Handler) EnableRecommendation(baseURL string) { h.recommendation.Enable(baseURL) }

// EnableEngagement points GET /api/me/notifications and GET /api/me/loyalty at Customer
// Engagement's base URL; empty keeps the routes off.
func (h *Handler) EnableEngagement(baseURL string) { h.engagement.Enable(baseURL) }

// SetEngagementTokenSource sets the service credential the BFF presents to Customer Engagement
// (scopes communication:read:any and loyalty:read:any).
func (h *Handler) SetEngagementTokenSource(ts TokenSource) { h.engagement.SetTokenSource(ts) }

// RegisterRoutes registers all API routes
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	// Customer routes
	mux.HandleFunc("GET /api/customers", h.SearchCustomers)
	mux.HandleFunc("POST /api/customers", h.CreateCustomer)
	mux.HandleFunc("GET /api/customers/{id}", h.GetCustomer)
	mux.HandleFunc("PUT /api/customers/{id}", h.UpdateCustomer)
	mux.HandleFunc("DELETE /api/customers/{id}", h.DeleteCustomer)
	mux.HandleFunc("POST /api/customers/{id}/interactions", h.LogInteraction)

	// Party routes
	h.partyHandler.RegisterRoutes(mux)

	// Catalog routes
	h.catalogHandler.RegisterRoutes(mux)

	// Order routes
	h.orderHandler.RegisterRoutes(mux)

	// Current-user provisioning routes (auth required — not in public allowlist)
	h.meHandler.RegisterRoutes(mux)

	// The caller's own products (auth required; registered only when Product Inventory is configured)
	h.productHandler.RegisterRoutes(mux)

	// The caller's own order (auth required; registered only when Order Management is configured)
	h.meOrderHandler.RegisterRoutes(mux)

	// The caller's installation appointment of their own order (auth required; registered only when
	// Appointment Management and Order Management are configured)
	h.appointment.RegisterRoutes(mux)

	// The caller's own product recommendations (auth required; registered only when the
	// Recommendation service is configured)
	h.recommendation.RegisterRoutes(mux)

	// The caller's own notifications and points balance (auth required; registered only when
	// Customer Engagement is configured)
	h.engagement.RegisterRoutes(mux)
}

func getHeaders(r *http.Request) map[string]any {
	headers := make(map[string]any)
	if auth := r.Header.Get("Authorization"); auth != "" {
		headers["Authorization"] = auth
	}
	// Extract user from context if available (set by Auth middleware)
	if user, ok := r.Context().Value(rabbitmq.ContextKeyUser).(string); ok {
		headers["user"] = user
	}
	return headers
}

// SearchCustomers handles GET /api/customers
// Query params: name, status, partyId
func (h *Handler) SearchCustomers(w http.ResponseWriter, r *http.Request) {
	payload := map[string]string{}

	if v := r.URL.Query().Get("search"); v != "" {
		payload["search"] = v
	}
	if v := r.URL.Query().Get("name"); v != "" {
		payload["name"] = v
	}
	if v := r.URL.Query().Get("status"); v != "" {
		payload["status"] = v
	}
	if v := r.URL.Query().Get("partyId"); v != "" {
		payload["partyId"] = v
	}

	ctx, cancel := context.WithTimeout(r.Context(), customerRPCTimeout)
	defer cancel()

	responseBytes, err := h.rpcClient.CallRPC(ctx, customerExchange, queryCustomerSearch, payload, getHeaders(r))
	if err != nil {
		writeRPCFailure(w, "search customers", err)
		return
	}
	if writeServiceReply(w, "search customers", responseBytes, http.StatusUnprocessableEntity) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(responseBytes)
}

// GetCustomer handles GET /api/customers/:id
func (h *Handler) GetCustomer(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		http.Error(w, "Customer ID is required", http.StatusBadRequest)
		return
	}

	payload := map[string]string{"id": id}

	ctx, cancel := context.WithTimeout(r.Context(), customerRPCTimeout)
	defer cancel()

	responseBytes, err := h.rpcClient.CallRPC(ctx, customerExchange, queryCustomerGet, payload, getHeaders(r))
	if err != nil {
		writeRPCFailure(w, "get customer", err)
		return
	}
	if writeServiceReply(w, "get customer", responseBytes, http.StatusNotFound) {
		return
	}

	responseBytes = h.enrichCustomerWithParty(ctx, r, responseBytes)

	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(responseBytes)
}

// jsonStringValue decodes a raw JSON string value and maps any other JSON value to "",
// so a malformed field degrades like a failed type assertion did.
func jsonStringValue(raw []byte) string {
	var s string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

// skipJSONSpace returns the index of the first non-whitespace byte at or after i.
func skipJSONSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\r' || b[i] == '\n') {
		i++
	}
	return i
}

// skipJSONString returns the index just past the string that starts at b[i] (a quote).
// b must be valid JSON, so the closing quote always exists.
func skipJSONString(b []byte, i int) int {
	for i++; ; i++ {
		switch b[i] {
		case '\\':
			i++
		case '"':
			return i + 1
		}
	}
}

// skipJSONValue returns the index just past the value that starts at b[i] (b is valid JSON).
func skipJSONValue(b []byte, i int) int {
	switch b[i] {
	case '"':
		return skipJSONString(b, i)
	case '{', '[':
		for depth := 0; ; i++ {
			switch b[i] {
			case '"':
				i = skipJSONString(b, i) - 1
			case '{', '[':
				depth++
			case '}', ']':
				if depth--; depth == 0 {
					return i + 1
				}
			}
		}
	}
	for i < len(b) && b[i] != ',' && b[i] != '}' && b[i] != ']' && b[i] != ' ' && b[i] != '\t' && b[i] != '\r' && b[i] != '\n' {
		i++
	}
	return i
}

// scanTopLevel calls visit for every member of the top-level JSON object in b, in order,
// with the member's decoded key and its raw value (duplicates are all visited, so a
// caller keeping the last one gets encoding/json map semantics). Keys are matched exactly,
// unlike encoding/json struct decoding, and an escaped key such as "party\u0054ype" is
// decoded first. ok is false when b is not valid JSON or not an object; a JSON null is an
// empty object, as it was when decoded into a map. Nothing is allocated for keys without
// escapes.
func scanTopLevel(b []byte, visit func(key, val []byte)) (ok bool) {
	if !json.Valid(b) {
		return false
	}
	i := skipJSONSpace(b, 0)
	if b[i] == 'n' {
		return true
	}
	if b[i] != '{' {
		return false
	}
	i = skipJSONSpace(b, i+1)
	for b[i] != '}' {
		end := skipJSONString(b, i)
		key := b[i+1 : end-1]
		if bytes.IndexByte(key, '\\') >= 0 {
			var decoded string
			_ = json.Unmarshal(b[i:end], &decoded) // valid: json.Valid accepted b
			key = []byte(decoded)
		}
		i = skipJSONSpace(b, end) // at ':'
		i = skipJSONSpace(b, i+1) // at the value
		valEnd := skipJSONValue(b, i)
		visit(key, b[i:valEnd])
		i = skipJSONSpace(b, valEnd)
		if b[i] == ',' {
			i = skipJSONSpace(b, i+1)
		}
	}
	return true
}

// enrichCustomerWithParty adds partyType and partyName to the customer reply when the
// customer has a partyId and the party can be fetched. Any failure returns the customer
// reply unchanged. Keys are matched exactly (as the original map[string]any code did) by
// scanning the top-level members, so untouched customer values are never re-parsed.
func (h *Handler) enrichCustomerWithParty(ctx context.Context, r *http.Request, customerBytes []byte) []byte {
	var partyID string
	var hasPartyKeys bool
	ok := scanTopLevel(customerBytes, func(key, val []byte) {
		switch string(key) {
		case "partyId":
			partyID = jsonStringValue(val)
		case "partyType", "partyName":
			hasPartyKeys = true
		}
	})
	if !ok || partyID == "" {
		return customerBytes
	}
	partyBytes, err := h.rpcClient.CallRPC(ctx, partyExchange, queryPartyGet, map[string]string{"id": partyID}, getHeaders(r))
	if err != nil {
		slog.Warn("failed to fetch party for enrichment", "party_id", partyID, "error", err)
		return customerBytes
	}
	var typ, given, family, trading string
	var errVal []byte
	if !scanTopLevel(partyBytes, func(key, val []byte) {
		switch string(key) {
		case "error":
			errVal = val
		case "@type":
			typ = jsonStringValue(val)
		case "givenName":
			given = jsonStringValue(val)
		case "familyName":
			family = jsonStringValue(val)
		case "tradingName":
			trading = jsonStringValue(val)
		}
	}) || (len(errVal) > 0 && string(errVal) != "null") {
		return customerBytes
	}
	var name string
	switch typ {
	case "Individual":
		name = given + " " + family
	case "Organization":
		name = trading
	}
	if hasPartyKeys {
		return overwriteCustomerParty(customerBytes, typ, name)
	}
	return spliceCustomerParty(customerBytes, typ, name)
}

// spliceCustomerParty appends partyType and partyName to the customer object without
// re-parsing it. The caller guarantees customerBytes is a non-empty-keyed JSON object
// (it has a partyId) with no top-level partyType or partyName key yet.
func spliceCustomerParty(customerBytes []byte, partyType, partyName string) []byte {
	body := bytes.TrimRight(customerBytes, " \t\r\n")
	body = body[:len(body)-1] // drop the closing brace
	// Marshalling a string cannot fail.
	typeJSON, _ := json.Marshal(partyType)
	nameJSON, _ := json.Marshal(partyName)
	out := make([]byte, 0, len(body)+len(typeJSON)+len(nameJSON)+32)
	out = append(out, body...)
	out = append(out, `,"partyType":`...)
	out = append(out, typeJSON...)
	out = append(out, `,"partyName":`...)
	out = append(out, nameJSON...)
	return append(out, '}')
}

// overwriteCustomerParty is the rare path for a customer that already carries a
// top-level partyType or partyName key (including an escaped spelling such as
// "party\u0054ype"): a plain splice would duplicate the key, so the object is decoded
// into raw values (untouched values are not re-parsed), the two keys replaced and the
// object re-encoded.
func overwriteCustomerParty(customerBytes []byte, partyType, partyName string) []byte {
	// The caller verified customerBytes is a JSON object, so this decode cannot fail.
	var customer map[string]json.RawMessage
	_ = json.Unmarshal(customerBytes, &customer)
	customer["partyType"], _ = json.Marshal(partyType)
	customer["partyName"], _ = json.Marshal(partyName)
	// Cannot fail: every value is a decoded (so valid) RawMessage or a marshalled string.
	enriched, _ := json.Marshal(customer)
	return enriched
}

// CreateCustomer handles POST /api/customers
func (h *Handler) CreateCustomer(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "Failed to read request body", http.StatusBadRequest)
		return
	}
	defer func() {
		_ = r.Body.Close()
	}()

	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "Invalid JSON body", http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), customerRPCTimeout)
	defer cancel()

	// Name Derivation Logic:
	// If partyId is present but name is missing, fetch party and derive name.
	partyID, _ := payload["partyId"].(string)
	name, _ := payload["name"].(string)

	if partyID != "" && name == "" {
		partyPayload := map[string]string{"id": partyID}
		partyBytes, err := h.rpcClient.CallRPC(ctx, partyExchange, queryPartyGet, partyPayload, getHeaders(r))
		if err != nil {
			// If we fail to get party, we log but maybe we should fail?
			// TMF says party must exist. If we can't check it, we can't derive name.
			// Let's assume we proceed and let backend validate party existence,
			// but we can't set name.
			slog.Warn("failed to fetch party for name derivation", "party_id", partyID, "error", err)
		} else {
			var party map[string]any
			if err := json.Unmarshal(partyBytes, &party); err == nil {
				derivedName := ""
				pType, _ := party["@type"].(string)
				switch pType {
				case "Individual":
					givenName, _ := party["givenName"].(string)
					familyName, _ := party["familyName"].(string)
					derivedName = givenName + " " + familyName
				case "Organization":
					derivedName, _ = party["tradingName"].(string)
				}

				if derivedName != "" {
					payload["name"] = derivedName
					slog.Info("derived customer name from party", "party_id", partyID, "derived_name", derivedName)
				}
			}
		}
	}

	responseBytes, err := h.rpcClient.CallRPC(ctx, customerExchange, cmdCustomerOnboard, payload, getHeaders(r))
	if err != nil {
		writeRPCFailure(w, "create customer", err)
		return
	}
	if writeServiceReply(w, "create customer", responseBytes, http.StatusUnprocessableEntity) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write(responseBytes)
}

// UpdateCustomer handles PUT /api/customers/:id
func (h *Handler) UpdateCustomer(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		http.Error(w, "Customer ID is required", http.StatusBadRequest)
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "Failed to read request body", http.StatusBadRequest)
		return
	}
	defer func() {
		_ = r.Body.Close()
	}()

	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "Invalid JSON body", http.StatusBadRequest)
		return
	}

	// Ensure ID is set in payload
	payload["id"] = id

	ctx, cancel := context.WithTimeout(r.Context(), customerRPCTimeout)
	defer cancel()

	responseBytes, err := h.rpcClient.CallRPC(ctx, customerExchange, cmdCustomerUpdate, payload, getHeaders(r))
	if err != nil {
		writeRPCFailure(w, "update customer", err)
		return
	}
	if writeServiceReply(w, "update customer", responseBytes, http.StatusUnprocessableEntity) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(responseBytes)
}

// DeleteCustomer handles DELETE /api/customers/:id
func (h *Handler) DeleteCustomer(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		http.Error(w, "Customer ID is required", http.StatusBadRequest)
		return
	}

	payload := map[string]string{"id": id}

	ctx, cancel := context.WithTimeout(r.Context(), customerRPCTimeout)
	defer cancel()

	_, err := h.rpcClient.CallRPC(ctx, customerExchange, cmdCustomerDelete, payload, getHeaders(r))
	if err != nil {
		writeRPCFailure(w, "delete customer", err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// LogInteraction handles POST /api/customers/:id/interactions
func (h *Handler) LogInteraction(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		http.Error(w, "Customer ID is required", http.StatusBadRequest)
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "Failed to read request body", http.StatusBadRequest)
		return
	}
	defer func() {
		_ = r.Body.Close()
	}()

	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "Invalid JSON body", http.StatusBadRequest)
		return
	}

	// Ensure Customer ID is set
	payload["customerId"] = id
	// Ensure ID is generated if not present, though backend might handle it.
	// But let's leave it to backend or payload content.

	ctx, cancel := context.WithTimeout(r.Context(), customerRPCTimeout)
	defer cancel()

	responseBytes, err := h.rpcClient.CallRPC(ctx, customerExchange, cmdCustomerLogInteraction, payload, getHeaders(r))
	if err != nil {
		writeRPCFailure(w, "log interaction", err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write(responseBytes)
}
