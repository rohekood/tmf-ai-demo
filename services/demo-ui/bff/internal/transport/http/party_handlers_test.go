package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPartyHandler_SearchParties(t *testing.T) {
	mockClient := &MockRPCClient{}
	handler := NewPartyHandler(mockClient)

	t.Run("Success", func(t *testing.T) {
		mockClient.CallRPCFunc = func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			if exchange != "tmf.party" || routingKey != "query.party.search" {
				t.Errorf("Unexpected exchange or routing key: %s, %s", exchange, routingKey)
			}
			return []byte(`[{"id":"1", "name":"Party 1"}]`), nil
		}

		req := httptest.NewRequest("GET", "/api/parties?givenName=John", nil)
		w := httptest.NewRecorder()

		handler.SearchParties(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("Expected status OK, got %v", w.Code)
		}
		if !strings.Contains(w.Body.String(), "Party 1") {
			t.Errorf("Expected response to contain 'Party 1', got %s", w.Body.String())
		}
	})

	t.Run("RPC Error", func(t *testing.T) {
		mockClient.CallRPCFunc = func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			return nil, errors.New("RPC failed")
		}

		req := httptest.NewRequest("GET", "/api/parties", nil)
		w := httptest.NewRecorder()

		handler.SearchParties(w, req)

		if w.Code != http.StatusInternalServerError {
			t.Errorf("Expected status InternalServerError, got %v", w.Code)
		}
	})
}

func TestPartyHandler_CreateParty(t *testing.T) {
	mockClient := &MockRPCClient{}
	handler := NewPartyHandler(mockClient)

	t.Run("Success", func(t *testing.T) {
		mockClient.CallRPCFunc = func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			if exchange != "tmf.party" || routingKey != "cmd.party.create" {
				t.Errorf("Unexpected exchange or routing key: %s, %s", exchange, routingKey)
			}
			return []byte(`{"id":"1"}`), nil
		}

		body := `{"givenName":"John"}`
		req := httptest.NewRequest("POST", "/api/parties", strings.NewReader(body))
		w := httptest.NewRecorder()

		handler.CreateParty(w, req)

		if w.Code != http.StatusCreated {
			t.Errorf("Expected status Created, got %v", w.Code)
		}
	})
}

func TestPartyHandler_GetParty(t *testing.T) {
	mockClient := &MockRPCClient{}
	handler := NewPartyHandler(mockClient)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /parties/{id}", handler.GetParty)

	t.Run("Success", func(t *testing.T) {
		mockClient.CallRPCFunc = func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			return []byte(`{"id":"123"}`), nil
		}

		req := httptest.NewRequest("GET", "/parties/123", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("Expected status OK, got %v", w.Code)
		}
	})
}

func TestPartyHandler_CRUD(t *testing.T) {
	mockClient := &MockRPCClient{}
	handler := NewPartyHandler(mockClient)
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)

	t.Run("CreateParty_Success", func(t *testing.T) {
		mockClient.CallRPCFunc = func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			return []byte(`{"id":"p1", "name":"Party 1"}`), nil
		}
		req := httptest.NewRequest("POST", "/api/parties", strings.NewReader(`{"name":"Party 1"}`))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusCreated && w.Code != http.StatusOK {
			t.Errorf("Expected status Created or OK, got %v", w.Code)
		}
	})

	t.Run("UpdateParty_Success", func(t *testing.T) {
		mockClient.CallRPCFunc = func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			return []byte(`{"id":"p1", "name":"Updated"}`), nil
		}
		req := httptest.NewRequest("PUT", "/api/parties/p1", strings.NewReader(`{"name":"Updated"}`))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusOK && w.Code != http.StatusAccepted {
			t.Errorf("Expected status OK or Accepted, got %v", w.Code)
		}
	})

	t.Run("PatchParty_Success", func(t *testing.T) {
		mockClient.CallRPCFunc = func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			return []byte(`{"id":"p1", "name":"Patched"}`), nil
		}
		req := httptest.NewRequest("PATCH", "/api/parties/p1", strings.NewReader(`{"name":"Patched"}`))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusOK && w.Code != http.StatusAccepted {
			t.Errorf("Expected status OK or Accepted, got %v", w.Code)
		}
	})

	t.Run("DeleteParty_Success", func(t *testing.T) {
		mockClient.CallRPCFunc = func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			return nil, nil
		}
		req := httptest.NewRequest("DELETE", "/api/parties/p1", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusNoContent && w.Code != http.StatusOK {
			t.Errorf("Expected status NoContent, got %v", w.Code)
		}
	})

	t.Run("Errors_SearchParties_RPCError", func(t *testing.T) {
		mockClient.CallRPCFunc = func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			return nil, errors.New("rpc error")
		}
		req := httptest.NewRequest("GET", "/api/parties", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Errorf("Expected 500, got %v", w.Code)
		}
	})

	t.Run("Errors_CreateParty_InvalidBody", func(t *testing.T) {
		req := httptest.NewRequest("POST", "/api/parties", strings.NewReader(`{invalid}`))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Errorf("Expected 400, got %v", w.Code)
		}
	})

	t.Run("Errors_UpdateParty_InvalidBody", func(t *testing.T) {
		req := httptest.NewRequest("PUT", "/api/parties/1", strings.NewReader(`{invalid}`))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Errorf("Expected 400, got %v", w.Code)
		}
	})

	t.Run("Errors_UpdateParty_RPCError", func(t *testing.T) {
		mockClient.CallRPCFunc = func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			return nil, errors.New("rpc error")
		}
		req := httptest.NewRequest("PUT", "/api/parties/1", strings.NewReader(`{"name":"P"}`))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Errorf("Expected 500, got %v", w.Code)
		}
	})

	t.Run("Errors_PatchParty_InvalidBody", func(t *testing.T) {
		req := httptest.NewRequest("PATCH", "/api/parties/1", strings.NewReader(`{invalid}`))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Errorf("Expected 400, got %v", w.Code)
		}
	})

	t.Run("Errors_PatchParty_RPCError", func(t *testing.T) {
		mockClient.CallRPCFunc = func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			return nil, errors.New("rpc error")
		}
		req := httptest.NewRequest("PATCH", "/api/parties/1", strings.NewReader(`{"name":"P"}`))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Errorf("Expected 500, got %v", w.Code)
		}
	})

	t.Run("Errors_DeleteParty_RPCError", func(t *testing.T) {
		mockClient.CallRPCFunc = func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			return nil, errors.New("rpc error")
		}
		req := httptest.NewRequest("DELETE", "/api/parties/1", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Errorf("Expected 500, got %v", w.Code)
		}
	})
}

func TestPartyHandler_AdditionalErrors(t *testing.T) {
	mockClient := &MockRPCClient{}
	handler := NewPartyHandler(mockClient)
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)

	tests := []struct {
		name   string
		method string
		path   string
		body   string
		err    error
		code   int
	}{
		{"SearchPartiesBad", "GET", "/api/parties?some=1", "", errors.New("rpc"), 500},
		{"GetPartyBad", "GET", "/api/parties/1", "", errors.New("rpc"), 500},
		{"CreatePartyBad", "POST", "/api/parties", "{", nil, 400},
		{"CreatePartyErr", "POST", "/api/parties", `{"name":"A"}`, errors.New("rpc"), 500},
		{"UpdatePartyBad", "PUT", "/api/parties/1", "{", nil, 400},
		{"UpdatePartyErr", "PUT", "/api/parties/1", `{"name":"A"}`, errors.New("rpc"), 500},
		{"PatchPartyBad", "PATCH", "/api/parties/1", "{", nil, 400},
		{"PatchPartyErr", "PATCH", "/api/parties/1", `{"name":"A"}`, errors.New("rpc"), 500},
		{"DeletePartyErr", "DELETE", "/api/parties/1", "", errors.New("rpc"), 500},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockClient.CallRPCFunc = func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
				return nil, tc.err
			}
			var req *http.Request
			if tc.body != "" {
				req = httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			} else {
				req = httptest.NewRequest(tc.method, tc.path, nil)
			}
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != tc.code {
				t.Errorf("expected %d got %d", tc.code, w.Code)
			}
		})
	}
}

// TestPartyHandler_ServiceErrorEnvelope: a backing service answers a failed command
// with an {"error": "...", "code": "..."} envelope. The BFF must turn it into a
// matching HTTP status and the JSON {error, correlationId} body, never a 2xx.
func TestPartyHandler_ServiceErrorEnvelope(t *testing.T) {
	const dup = `{"error":"a party with these details already exists","code":"ALREADY_EXISTS"}`
	cases := []struct {
		name    string
		call    func(*PartyHandler, http.ResponseWriter, *http.Request)
		method  string
		path    string
		reply   string
		want    int
		wantMsg string
	}{
		{"create duplicate", (*PartyHandler).CreateParty, "POST", "/api/parties", dup, http.StatusConflict, "a party with these details already exists"},
		{"create invalid", (*PartyHandler).CreateParty, "POST", "/api/parties", `{"error":"invalid payload","code":"INVALID_INPUT"}`, http.StatusUnprocessableEntity, "invalid payload"},
		{"create unsafe attachment url", (*PartyHandler).CreateParty, "POST", "/api/parties", `{"error":"attachment url must be an absolute http or https URL","code":"INVALID_INPUT"}`, http.StatusUnprocessableEntity, "attachment url must be an absolute http or https URL"},
		{"create no code", (*PartyHandler).CreateParty, "POST", "/api/parties", `{"error":"boom"}`, http.StatusUnprocessableEntity, "boom"},
		{"create internal", (*PartyHandler).CreateParty, "POST", "/api/parties", `{"error":"internal error","code":"INTERNAL"}`, http.StatusBadGateway, "internal error"},
		{"update not found", (*PartyHandler).UpdateParty, "PUT", "/api/parties/p1", `{"error":"party not found","code":"NOT_FOUND"}`, http.StatusNotFound, "party not found"},
		{"update duplicate", (*PartyHandler).UpdateParty, "PUT", "/api/parties/p1", dup, http.StatusConflict, "a party with these details already exists"},
		{"patch duplicate", (*PartyHandler).PatchParty, "PATCH", "/api/parties/p1", dup, http.StatusConflict, "a party with these details already exists"},
		{"patch no code", (*PartyHandler).PatchParty, "PATCH", "/api/parties/p1", `{"error":"x"}`, http.StatusUnprocessableEntity, "x"},
		{"get not found", (*PartyHandler).GetParty, "GET", "/api/parties/p1", `{"error":"party not found","code":"NOT_FOUND"}`, http.StatusNotFound, "party not found"},
		{"get no code", (*PartyHandler).GetParty, "GET", "/api/parties/p1", `{"error":"x"}`, http.StatusNotFound, "x"},
		{"search error", (*PartyHandler).SearchParties, "GET", "/api/parties", `{"error":"internal error","code":"INTERNAL"}`, http.StatusBadGateway, "internal error"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			client := &MockRPCClient{CallRPCFunc: func(context.Context, string, string, any, map[string]any) ([]byte, error) {
				return []byte(c.reply), nil
			}}
			h := NewPartyHandler(client)
			mux := http.NewServeMux()
			mux.HandleFunc(c.method+" "+strings.Replace(c.path, "p1", "{id}", 1), func(w http.ResponseWriter, r *http.Request) { c.call(h, w, r) })
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest(c.method, c.path, strings.NewReader(`{"@type":"Individual"}`)))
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
			if ct := w.Header().Get("Content-Type"); ct != "application/json" {
				t.Errorf("content-type = %q", ct)
			}
		})
	}
}
