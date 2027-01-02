package http

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"tmf/pkg/rabbitmq"
	"tmf/services/self-service/bff/internal/auth"
)

// normalizeEmail lower-cases and trims an email so it matches the
// case-insensitive uniqueness constraint and is resolved consistently.
func normalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// Provisioning status discriminators returned by GET /api/me/customer.
const (
	provisionStatusReady         = "ready"          // customer already exists
	provisionStatusNeedsParty    = "needs_party"    // neither party nor customer exists
	provisionStatusNeedsCustomer = "needs_customer" // party exists, customer does not
)

// MeHandler serves the "current user" provisioning endpoints. It resolves and
// creates the Customer (and underlying Party) that backs the logged-in user,
// linked by email.
type MeHandler struct {
	rpcClient RPCClient
	customers *callerCustomerCache // the status-poll owner check (resolveCallerCustomerIDCached)
	identity  IdentitySync         // nil: the customer id is not written to the identity provider
}

// IdentitySync writes the customer id of a user to the identity provider's app_metadata
// (docs/interfaces/external/identity-provider.md 2.2). It must return at once and never fail the
// caller: retries and logging are its own.
type IdentitySync interface {
	CustomerProvisioned(userID, customerID string)
}

// SetIdentitySync turns the write of app_metadata.customer_id after provisioning on; nil keeps it off.
func (h *MeHandler) SetIdentitySync(s IdentitySync) { h.identity = s }

// syncIdentity hands the provisioned customer to the identity sync (after the reply is decided; it
// does not block). A token without a subject or a customer reply without an id is skipped: a guess
// is worse than no claim.
func (h *MeHandler) syncIdentity(r *http.Request, customer json.RawMessage) {
	if h.identity == nil {
		return
	}
	sub, _ := r.Context().Value(rabbitmq.ContextKeyUser).(string)
	var c struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(customer, &c); err != nil || c.ID == "" || sub == "" {
		slog.Warn("provision: customer id not written to the identity provider: no customer id or no token subject")
		return
	}
	h.identity.CustomerProvisioned(sub, c.ID)
}

// NewMeHandler creates a MeHandler.
func NewMeHandler(client RPCClient) *MeHandler {
	return &MeHandler{rpcClient: client, customers: newCallerCustomerCache()}
}

// resolveEmail returns the caller's verified email, taken only from the signed
// access-token claim (`https://tmf-demo/email`). It never reads a client-supplied
// value. Returns false when no verified email is present, in which case the
// caller fails closed with 401.
func (h *MeHandler) resolveEmail(r *http.Request) (string, bool) {
	if email, ok := auth.EmailFromContext(r.Context()); ok {
		return normalizeEmail(email), true
	}
	return "", false
}

// RegisterRoutes registers the provisioning routes. These are NOT in the public
// allowlist, so the auth middleware requires a valid JWT for them.
func (h *MeHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/me/customer", h.ResolveCustomer)
	mux.HandleFunc("POST /api/me/provision", h.Provision)
}

type meResolveResponse struct {
	Status   string          `json:"status"`
	PartyID  string          `json:"partyId,omitempty"`
	Customer json.RawMessage `json:"customer,omitempty"`
}

// provisionRequest carries only profile fields. Identity (email) is taken from
// the verified token, never from the body.
type provisionRequest struct {
	GivenName  string `json:"givenName"`
	FamilyName string `json:"familyName"`
	Phone      string `json:"phone,omitempty"`
	Street     string `json:"street,omitempty"`
	City       string `json:"city,omitempty"`
	Postcode   string `json:"postcode,omitempty"`
	Country    string `json:"country,omitempty"`
}

// ResolveCustomer resolves the caller's customer by email:
//
//	party-by-email -> customer-by-party_id
//
// and reports whether provisioning is still needed.
func (h *MeHandler) ResolveCustomer(w http.ResponseWriter, r *http.Request) {
	email, ok := h.resolveEmail(r)
	if !ok {
		http.Error(w, "Verified email required", http.StatusUnauthorized)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), customerRPCTimeout)
	defer cancel()
	headers := getHeaders(r)

	partyID, found, err := h.findPartyByEmail(ctx, email, headers)
	if err != nil {
		writeRPCFailure(w, "resolve party", err)
		return
	}
	if !found {
		writeJSON(w, http.StatusOK, meResolveResponse{Status: provisionStatusNeedsParty})
		return
	}

	customer, found, err := h.findCustomerByPartyID(ctx, partyID, headers)
	if err != nil {
		writeRPCFailure(w, "resolve customer", err)
		return
	}
	if !found {
		writeJSON(w, http.StatusOK, meResolveResponse{Status: provisionStatusNeedsCustomer, PartyID: partyID})
		return
	}

	writeJSON(w, http.StatusOK, meResolveResponse{Status: provisionStatusReady, PartyID: partyID, Customer: customer})
}

// Provision creates the Party (if missing) and Customer (if missing) for the
// caller, linked by email. It is idempotent: each step re-resolves by
// email/party_id, so a retry after a partial failure completes the remaining
// step without duplicating.
func (h *MeHandler) Provision(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "Failed to read request body", http.StatusBadRequest)
		return
	}
	defer func() { _ = r.Body.Close() }()

	var req provisionRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "Invalid JSON body", http.StatusBadRequest)
		return
	}

	// Identity comes only from a verified source (signed token claim, else a
	// trusted /userinfo lookup) — never from the request body. Fail closed if it
	// cannot be established.
	email, ok := h.resolveEmail(r)
	if !ok {
		http.Error(w, "Verified email required", http.StatusUnauthorized)
		return
	}

	if req.GivenName == "" || req.FamilyName == "" {
		http.Error(w, "givenName and familyName are required", http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), customerRPCTimeout)
	defer cancel()
	headers := getHeaders(r)

	// 1. Find-or-create party (keyed by email).
	partyID, found, err := h.findPartyByEmail(ctx, email, headers)
	if err != nil {
		writeRPCFailure(w, "look up party", err)
		return
	}
	if !found {
		partyID = uuid.New().String()
		if err := h.createParty(ctx, partyID, email, req, headers); err != nil {
			// A concurrent provisioning request may have created the party first,
			// tripping the unique-email constraint. Re-resolve by email and
			// continue if it now exists; otherwise surface the error.
			slog.Warn("provision: party create failed, re-resolving by email", "error", err)
			existingID, exists, lookupErr := h.findPartyByEmail(ctx, email, headers)
			if lookupErr != nil || !exists {
				writeRPCFailure(w, "create party", err)
				return
			}
			partyID = existingID
		}
	}

	// 2. Find-or-create customer (keyed by party_id).
	customer, found, err := h.findCustomerByPartyID(ctx, partyID, headers)
	if err != nil {
		writeRPCFailure(w, "look up customer", err)
		return
	}
	if !found {
		customer, err = h.createCustomer(ctx, partyID, email, req, headers)
		if err != nil {
			writeRPCFailure(w, "create customer", err)
			return
		}
	}

	h.syncIdentity(r, customer)
	writeJSON(w, http.StatusCreated, meResolveResponse{Status: provisionStatusReady, PartyID: partyID, Customer: customer})
}

// resolveCallerCustomerID resolves the caller's customer from the verified email claim (party by
// email, then customer by party id) as /api/me/customer does. It never reads a client-supplied
// value, and an ambiguous party or customer match fails closed (409). ok is false once an error
// response was written; found is false when the caller has no customer yet.
func (h *MeHandler) resolveCallerCustomerID(w http.ResponseWriter, r *http.Request) (id string, found, ok bool) {
	email, verified := h.resolveEmail(r)
	if !verified {
		http.Error(w, "Verified email required", http.StatusUnauthorized)
		return "", false, false
	}
	ctx, cancel := context.WithTimeout(r.Context(), customerRPCTimeout)
	defer cancel()
	headers := getHeaders(r)

	partyID, found, err := h.findPartyByEmail(ctx, email, headers)
	if err != nil {
		writeRPCFailure(w, "resolve party", err)
		return "", false, false
	}
	if !found {
		return "", false, true
	}
	customer, found, err := h.findCustomerByPartyID(ctx, partyID, headers)
	if err != nil {
		writeRPCFailure(w, "resolve customer", err)
		return "", false, false
	}
	if !found {
		return "", false, true
	}
	var c struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(customer, &c); err != nil || c.ID == "" {
		// Never forward an empty scope: a guess is worse than a failure.
		writeRPCFailure(w, "resolve customer", errors.New("customer reply has no id"))
		return "", false, false
	}
	return c.ID, true, true
}

// findPartyByEmail returns the id of the party owning the given email, if any.
func (h *MeHandler) findPartyByEmail(ctx context.Context, email string, headers map[string]any) (string, bool, error) {
	respBytes, err := h.rpcClient.CallRPC(ctx, partyExchange, queryPartySearch, map[string]any{"email": email}, headers)
	if err != nil {
		return "", false, err
	}
	first, ok, err := firstResult(respBytes)
	if err != nil || !ok {
		return "", false, err
	}
	id, _ := first["id"].(string)
	return id, id != "", nil
}

// findCustomerByPartyID returns the customer for the given party id, if any.
func (h *MeHandler) findCustomerByPartyID(ctx context.Context, partyID string, headers map[string]any) (json.RawMessage, bool, error) {
	respBytes, err := h.rpcClient.CallRPC(ctx, customerExchange, queryCustomerSearch, map[string]any{"partyId": partyID}, headers)
	if err != nil {
		return nil, false, err
	}
	var customers []json.RawMessage
	if err := json.Unmarshal(respBytes, &customers); err != nil {
		return nil, false, err
	}
	if len(customers) == 0 {
		return nil, false, nil
	}
	if len(customers) > 1 {
		return nil, false, errAmbiguousMatch("customer")
	}
	return customers[0], true, nil
}

// createParty issues cmd.party.create for an Individual with the email (and any
// supplied phone/address) as contact mediums.
func (h *MeHandler) createParty(ctx context.Context, partyID, email string, req provisionRequest, headers map[string]any) error {
	contactMediums := []map[string]any{
		{"mediumType": "email", "value": email, "preferred": true},
	}
	if req.Phone != "" {
		contactMediums = append(contactMediums, map[string]any{"mediumType": "phone", "value": req.Phone})
	}
	if req.Street != "" || req.City != "" || req.Postcode != "" || req.Country != "" {
		contactMediums = append(contactMediums, map[string]any{
			"mediumType": "address",
			"street1":    req.Street,
			"city":       req.City,
			"postcode":   req.Postcode,
			"country":    req.Country,
		})
	}

	payload := map[string]any{
		"@type":          "Individual",
		"id":             partyID,
		"givenName":      req.GivenName,
		"familyName":     req.FamilyName,
		"contactMediums": contactMediums,
	}

	respBytes, err := h.rpcClient.CallRPC(ctx, partyExchange, cmdPartyCreate, payload, headers)
	if err != nil {
		return err
	}
	return replyError(respBytes)
}

// createCustomer issues cmd.customer.onboard referencing the party.
func (h *MeHandler) createCustomer(ctx context.Context, partyID, email string, req provisionRequest, headers map[string]any) (json.RawMessage, error) {
	payload := map[string]any{
		"id":        uuid.New().String(),
		"name":      req.GivenName + " " + req.FamilyName,
		"partyId":   partyID,
		"partyType": "Individual",
		"contactMediums": []map[string]any{
			{"mediumType": "email", "value": email, "preferred": true},
		},
	}

	respBytes, err := h.rpcClient.CallRPC(ctx, customerExchange, cmdCustomerOnboard, payload, headers)
	if err != nil {
		return nil, err
	}
	if err := replyError(respBytes); err != nil {
		return nil, err
	}
	return respBytes, nil
}

// errAmbiguousMatch is the fail-closed error for an identity lookup that matched
// more than one record. It is a CONFLICT reply, so writeRPCFailure answers 409
// (the same status the BFF uses for other upstream data conflicts) with a generic
// message and never picks one of the matches.
func errAmbiguousMatch(kind string) error {
	return &rpcReplyError{msg: "More than one " + kind + " matches this account; contact support", code: "CONFLICT"}
}

// firstResult unmarshals an RPC search reply (a JSON array) and returns its only
// element as a generic map. More than one element is an error: the caller's
// identity must resolve to exactly one record.
func firstResult(respBytes []byte) (map[string]any, bool, error) {
	var arr []map[string]any
	if err := json.Unmarshal(respBytes, &arr); err != nil {
		return nil, false, err
	}
	if len(arr) == 0 {
		return nil, false, nil
	}
	if len(arr) > 1 {
		return nil, false, errAmbiguousMatch("party")
	}
	return arr[0], true, nil
}

// replyError returns a non-nil error when an RPC reply is an {"error": "..."}
// envelope rather than a successful entity.
func replyError(respBytes []byte) error {
	var env struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	if err := json.Unmarshal(respBytes, &env); err == nil && env.Error != "" {
		return &rpcReplyError{msg: env.Error, code: env.Code}
	}
	return nil
}

type rpcReplyError struct{ msg, code string }

func (e *rpcReplyError) Error() string { return e.msg }

// writeJSON writes v as a JSON response with the given status code.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
