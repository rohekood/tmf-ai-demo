package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestCustomerHandler_ServiceErrorEnvelope: customer-management answers a failed
// command or query with an {"error","code"} envelope. The BFF must turn it into a
// matching HTTP status and the JSON {error, correlationId} body, never a 2xx.
func TestCustomerHandler_ServiceErrorEnvelope(t *testing.T) {
	const missingParty = `{"error":"party not found","code":"NOT_FOUND"}`
	cases := []struct {
		name    string
		method  string
		path    string
		reply   string
		want    int
		wantMsg string
	}{
		{"create missing party", "POST", "/api/customers", missingParty, http.StatusNotFound, "party not found"},
		{"create duplicate", "POST", "/api/customers", `{"error":"customer exists","code":"ALREADY_EXISTS"}`, http.StatusConflict, "customer exists"},
		{"create invalid", "POST", "/api/customers", `{"error":"bad","code":"INVALID_INPUT"}`, http.StatusUnprocessableEntity, "bad"},
		{"create internal", "POST", "/api/customers", `{"error":"internal error","code":"INTERNAL"}`, http.StatusBadGateway, "internal error"},
		{"create no code", "POST", "/api/customers", `{"error":"boom"}`, http.StatusUnprocessableEntity, "boom"},
		{"update not found", "PUT", "/api/customers/c1", `{"error":"customer not found","code":"NOT_FOUND"}`, http.StatusNotFound, "customer not found"},
		{"update no code", "PUT", "/api/customers/c1", `{"error":"x"}`, http.StatusUnprocessableEntity, "x"},
		{"get not found", "GET", "/api/customers/c1", `{"error":"customer not found","code":"NOT_FOUND"}`, http.StatusNotFound, "customer not found"},
		{"get no code", "GET", "/api/customers/c1", `{"error":"x"}`, http.StatusNotFound, "x"},
		{"get internal", "GET", "/api/customers/c1", `{"error":"internal error","code":"INTERNAL"}`, http.StatusBadGateway, "internal error"},
		{"search internal", "GET", "/api/customers", `{"error":"internal error","code":"INTERNAL"}`, http.StatusBadGateway, "internal error"},
		{"search no code", "GET", "/api/customers", `{"error":"x"}`, http.StatusUnprocessableEntity, "x"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			client := &MockRPCClient{CallRPCFunc: func(_ context.Context, _, key string, _ any, _ map[string]any) ([]byte, error) {
				if key == queryPartyGet {
					return []byte(`{"@type":"Individual","givenName":"A","familyName":"B"}`), nil
				}
				return []byte(c.reply), nil
			}}
			mux := http.NewServeMux()
			NewHandler(client, nil).RegisterRoutes(mux)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest(c.method, c.path, strings.NewReader(`{"partyId":"p1"}`)))
			if w.Code != c.want {
				t.Fatalf("status = %d, want %d (body %s)", w.Code, c.want, w.Body)
			}
			var body struct{ Error, CorrelationID string }
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body.Error != c.wantMsg || body.CorrelationID == "" {
				t.Errorf("body = %s, want error %q and a correlationId", w.Body, c.wantMsg)
			}
		})
	}
}

// TestGetCustomer_PartyEnrichmentIgnoresErrorEnvelope: a party error envelope during
// enrichment must not stamp an empty partyType/partyName on the customer.
func TestGetCustomer_PartyEnrichmentIgnoresErrorEnvelope(t *testing.T) {
	client := &MockRPCClient{CallRPCFunc: func(_ context.Context, _, key string, _ any, _ map[string]any) ([]byte, error) {
		if key == queryPartyGet {
			return []byte(`{"error":"party not found","code":"NOT_FOUND"}`), nil
		}
		return []byte(`{"id":"c1","partyId":"p1"}`), nil
	}}
	mux := http.NewServeMux()
	NewHandler(client, nil).RegisterRoutes(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/customers/c1", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var got map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if _, ok := got["partyType"]; ok {
		t.Errorf("partyType set from error envelope: %v", got)
	}
}

// TestCustomerCreate_NameDerivationIgnoresPartyError: a party error envelope must not
// leave the onboard payload with a bogus name.
func TestCustomerCreate_NameDerivationIgnoresPartyError(t *testing.T) {
	var onboard map[string]any
	client := &MockRPCClient{CallRPCFunc: func(_ context.Context, _, key string, p any, _ map[string]any) ([]byte, error) {
		if key == queryPartyGet {
			return []byte(`{"error":"party not found","code":"NOT_FOUND"}`), nil
		}
		onboard = p.(map[string]any)
		return []byte(`{"id":"c1"}`), nil
	}}
	mux := http.NewServeMux()
	NewHandler(client, nil).RegisterRoutes(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("POST", "/api/customers", strings.NewReader(`{"partyId":"p1"}`)))
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d", w.Code)
	}
	if _, ok := onboard["name"]; ok {
		t.Errorf("name derived from error envelope: %v", onboard)
	}
}
