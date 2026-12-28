package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// errLeaky imitates the transport/RPC text that must never reach a browser.
var errLeaky = errors.New("failed to publish request: dial tcp 10.1.2.3:5672: amqp secret-internal-detail")

var internalFragments = []string{"amqp", "dial tcp", "10.1.2.3", "secret-internal-detail", "failed to publish", "context deadline"}

type failureResponse struct {
	Error         string `json:"error"`
	CorrelationID string `json:"correlationId"`
}

func assertSanitised(t *testing.T, w *httptest.ResponseRecorder, wantStatus int) failureResponse {
	t.Helper()
	if w.Code != wantStatus {
		t.Fatalf("status = %d, want %d (body %q)", w.Code, wantStatus, w.Body.String())
	}
	body := strings.ToLower(w.Body.String())
	for _, frag := range internalFragments {
		if strings.Contains(body, frag) {
			t.Fatalf("response leaks %q: %s", frag, w.Body.String())
		}
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type = %q", ct)
	}
	var resp failureResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("body is not JSON: %v (%q)", err, w.Body.String())
	}
	if !strings.HasPrefix(resp.Error, "Failed to ") || resp.CorrelationID == "" || !strings.Contains(resp.Error, resp.CorrelationID) {
		t.Fatalf("unexpected body %+v", resp)
	}
	return resp
}

// Every RPC-backed route must answer an RPC/publish failure with a sanitised body.
func TestHandlers_RPCFailuresDoNotLeakInternals(t *testing.T) {
	client := &MockRPCClient{
		CallRPCFunc: func(context.Context, string, string, any, map[string]any) ([]byte, error) {
			return nil, errLeaky
		},
		PublishCommandFunc: func(context.Context, string, string, any) error { return errLeaky },
	}
	mux := http.NewServeMux()
	NewHandler(client, nil).RegisterRoutes(mux)

	const j = `{"cartId":"c1","name":"x"}`
	routes := []struct{ method, path, body string }{
		{"GET", "/api/catalogs", ""}, {"POST", "/api/catalogs", j}, {"PUT", "/api/catalogs/1", j}, {"DELETE", "/api/catalogs/1", ""},
		{"GET", "/api/categories", ""}, {"POST", "/api/categories", j}, {"PUT", "/api/categories/1", j}, {"DELETE", "/api/categories/1", ""},
		{"GET", "/api/specifications", ""}, {"POST", "/api/specifications", j}, {"PUT", "/api/specifications/1", j}, {"DELETE", "/api/specifications/1", ""},
		{"GET", "/api/offerings", ""}, {"POST", "/api/offerings", j}, {"PUT", "/api/offerings/1", j}, {"DELETE", "/api/offerings/1", ""},
		{"GET", "/api/customers", ""}, {"POST", "/api/customers", `{"partyId":"p1","name":"x"}`}, {"GET", "/api/customers/1", ""},
		{"PUT", "/api/customers/1", j}, {"DELETE", "/api/customers/1", ""}, {"POST", "/api/customers/1/interactions", j},
		{"GET", "/api/parties", ""}, {"POST", "/api/parties", j}, {"GET", "/api/parties/1", ""}, {"PUT", "/api/parties/1", j},
		{"PATCH", "/api/parties/1", j}, {"DELETE", "/api/parties/1", ""}, {"DELETE", "/api/parties/1/purge", ""},
		{"POST", "/api/qualification/check", `{"address":{"street":"Main St"},"customerId":"c1"}`},
		{"GET", "/api/qualification/session/s1", ""}, {"POST", "/api/cart/items", `{"cartId":"11111111-1111-4111-8111-111111111111","offeringId":"o1","quantity":1}`},
		{"GET", "/api/cart/11111111-1111-4111-8111-111111111111", ""}, {"DELETE", "/api/cart/11111111-1111-4111-8111-111111111111/items/22222222-2222-4222-8222-222222222222", ""},
		{"POST", "/api/orders/checkout", `{"cartId":"11111111-1111-4111-8111-111111111111","customerId":"cu1","paymentDetails":{"token":"tok_mock_visa_4242"}}`}, {"GET", "/api/orders/saga/11111111-1111-4111-8111-111111111111", ""},
	}
	for _, rt := range routes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, asCaller(httptest.NewRequest(rt.method, rt.path, strings.NewReader(rt.body))))
			assertSanitised(t, w, http.StatusInternalServerError)
		})
	}
}

func TestMeHandlers_RPCFailuresDoNotLeakInternals(t *testing.T) {
	client := &MockRPCClient{CallRPCFunc: func(context.Context, string, string, any, map[string]any) ([]byte, error) {
		return nil, errLeaky
	}}
	h := NewMeHandler(client)
	for name, call := range map[string]func(http.ResponseWriter, *http.Request){"resolve": h.ResolveCustomer, "provision": h.Provision} {
		t.Run(name, func(t *testing.T) {
			w := httptest.NewRecorder()
			call(w, withEmail(httptest.NewRequest("POST", "/", strings.NewReader(`{"givenName":"A","familyName":"B"}`)), "u@example.com"))
			assertSanitised(t, w, http.StatusInternalServerError)
		})
	}
}

func TestWriteRPCFailure(t *testing.T) {
	t.Run("timeout is a 504 with a safe message", func(t *testing.T) {
		w := httptest.NewRecorder()
		writeRPCFailure(w, "create party", fmt.Errorf("rpc: %w", context.DeadlineExceeded))
		resp := assertSanitised(t, w, http.StatusGatewayTimeout)
		if !strings.Contains(resp.Error, "did not respond in time") {
			t.Errorf("error = %q", resp.Error)
		}
	})
	t.Run("a service-authored reply error is passed through as 422", func(t *testing.T) {
		w := httptest.NewRecorder()
		writeRPCFailure(w, "create party", fmt.Errorf("wrapped: %w", &rpcReplyError{msg: "email already registered"}))
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d", w.Code)
		}
		var resp failureResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Error != "email already registered" || resp.CorrelationID == "" {
			t.Errorf("body = %q err = %v", w.Body.String(), err)
		}
	})
	t.Run("the detail is logged with the correlation id the client got", func(t *testing.T) {
		var buf strings.Builder
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
		defer slog.SetDefault(old)

		w := httptest.NewRecorder()
		writeRPCFailure(w, "get cart", errLeaky)
		resp := assertSanitised(t, w, http.StatusInternalServerError)
		logged := buf.String()
		if !strings.Contains(logged, "secret-internal-detail") || !strings.Contains(logged, resp.CorrelationID) || !strings.Contains(logged, "get cart") {
			t.Errorf("log = %q", logged)
		}
	})
}

// The operation phrase reads as "Failed to <verb> <noun>" (not "Failed to updating catalog").
func TestCatalogHandlers_FailureWording(t *testing.T) {
	client := &MockRPCClient{CallRPCFunc: func(context.Context, string, string, any, map[string]any) ([]byte, error) {
		return nil, errLeaky
	}}
	mux := http.NewServeMux()
	NewCatalogHandler(client).RegisterRoutes(mux)
	for method, want := range map[string]string{"POST": "Failed to create catalog.", "GET": "Failed to get catalog.", "DELETE": "Failed to delete catalog."} {
		path := "/api/catalogs"
		if method != "POST" {
			path += "/1"
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(`{"name":"x"}`)))
		if resp := assertSanitised(t, w, http.StatusInternalServerError); !strings.HasPrefix(resp.Error, want) {
			t.Errorf("%s: error = %q, want prefix %q", method, resp.Error, want)
		}
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("PUT", "/api/catalogs/1", strings.NewReader(`{"name":"x"}`)))
	if resp := assertSanitised(t, w, http.StatusInternalServerError); !strings.HasPrefix(resp.Error, "Failed to update catalog.") {
		t.Errorf("PUT: error = %q", resp.Error)
	}
}
