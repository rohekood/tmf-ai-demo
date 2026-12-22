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
	hub            *Hub
}

// NewHandler creates a new Handler
func NewHandler(client RPCClient, hub *Hub) *Handler {
	return &Handler{
		rpcClient:      client,
		partyHandler:   NewPartyHandler(client),
		catalogHandler: NewCatalogHandler(client),
		orderHandler:   NewOrderHandler(client),
		meHandler:      NewMeHandler(client),
		hub:            hub,
	}
}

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

// lenientString decodes a JSON string and maps any other JSON value to "", so a
// malformed party field degrades like a failed type assertion did.
type lenientString string

func (l *lenientString) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) != nil {
		s = ""
	}
	*l = lenientString(s)
	return nil
}

// enrichmentParty holds the only party fields enrichment reads.
type enrichmentParty struct {
	Error       json.RawMessage `json:"error"`
	Type        lenientString   `json:"@type"`
	GivenName   lenientString   `json:"givenName"`
	FamilyName  lenientString   `json:"familyName"`
	TradingName lenientString   `json:"tradingName"`
}

// name is the display name derived from the party type.
func (p *enrichmentParty) name() string {
	switch p.Type {
	case "Individual":
		return string(p.GivenName + " " + p.FamilyName)
	case "Organization":
		return string(p.TradingName)
	}
	return ""
}

// enrichCustomerWithParty adds partyType and partyName to the customer reply when the
// customer has a partyId and the party can be fetched. Any failure returns the customer
// reply unchanged. Untouched customer values stay raw (map[string]json.RawMessage), so
// they are not re-parsed.
func (h *Handler) enrichCustomerWithParty(ctx context.Context, r *http.Request, customerBytes []byte) []byte {
	// Cheap typed probe first: replies without a usable partyId never build the raw map.
	var probe struct {
		PartyID lenientString `json:"partyId"`
	}
	if json.Unmarshal(customerBytes, &probe) != nil || probe.PartyID == "" {
		return customerBytes
	}
	partyID := string(probe.PartyID)
	partyBytes, err := h.rpcClient.CallRPC(ctx, partyExchange, queryPartyGet, map[string]string{"id": partyID}, getHeaders(r))
	if err != nil {
		slog.Warn("failed to fetch party for enrichment", "party_id", partyID, "error", err)
		return customerBytes
	}
	var party enrichmentParty
	if json.Unmarshal(partyBytes, &party) != nil || (len(party.Error) > 0 && string(party.Error) != "null") {
		return customerBytes
	}
	typ, name := party.Type, party.name()
	if bytes.Contains(customerBytes, []byte(`"partyType"`)) || bytes.Contains(customerBytes, []byte(`"partyName"`)) {
		return overwriteCustomerParty(customerBytes, typ, name)
	}
	return spliceCustomerParty(customerBytes, typ, name)
}

// spliceCustomerParty appends partyType and partyName to the customer object without
// re-parsing it. The caller guarantees customerBytes is a non-empty JSON object (it has
// a partyId) that has no partyType or partyName key yet.
func spliceCustomerParty(customerBytes []byte, partyType lenientString, partyName string) []byte {
	body := bytes.TrimRight(customerBytes, " \t\r\n")
	body = body[:len(body)-1] // drop the closing brace
	// Marshalling a string cannot fail.
	typeJSON, _ := json.Marshal(string(partyType))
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
// partyType or partyName key: a plain splice would duplicate the key, so the object is
// decoded into raw values (untouched values are not re-parsed), the two keys replaced
// and the object re-encoded.
func overwriteCustomerParty(customerBytes []byte, partyType lenientString, partyName string) []byte {
	// The caller verified customerBytes is a JSON object, so this decode cannot fail.
	var customer map[string]json.RawMessage
	_ = json.Unmarshal(customerBytes, &customer)
	customer["partyType"], _ = json.Marshal(string(partyType))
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
