package http

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func paymentConfigGet(h *OrderHandler) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/payment/config", nil))
	return w
}

// The shop's browser learns from the BFF which provider's hosted capture to load and with which
// publishable key, so there is one place to configure it.
func TestPaymentConfig_TellsTheBrowserWhichCaptureToLoad(t *testing.T) {
	h := NewOrderHandler(&MockRPCClient{})
	h.EnablePaymentCapture("stripe", "pk_live_x")
	w := paymentConfigGet(h)
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("got %d %s", w.Code, w.Header().Get("Content-Type"))
	}
	got := decode(t, w)
	if got["provider"] != "stripe" || got["publishableKey"] != "pk_live_x" || got["mock"] != false || len(got) != 3 {
		t.Errorf("body = %v", got)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store: the answer follows the deployment's config", w.Header().Get("Cache-Control"))
	}

	h.EnablePaymentCapture("mock", "")
	got = decode(t, paymentConfigGet(h))
	if got["provider"] != "mock" || got["mock"] != true || got["publishableKey"] != "" {
		t.Errorf("mock body = %v", got)
	}
}

// Without a configured capture the browser is told so (503), not given a guess.
func TestPaymentConfig_NotConfigured(t *testing.T) {
	w := paymentConfigGet(NewOrderHandler(&MockRPCClient{}))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("got %d %s, want 503", w.Code, w.Body)
	}
}

// The Handler that main wires passes the capture on to the checkout routes it registers.
func TestHandler_EnablePaymentCaptureReachesTheRoute(t *testing.T) {
	h := NewHandler(&MockRPCClient{}, nil)
	h.EnablePaymentCapture("stripe", "pk_live_x")
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/payment/config", nil))
	if got := decode(t, w); w.Code != http.StatusOK || got["provider"] != "stripe" {
		t.Fatalf("got %d %v", w.Code, got)
	}
}
