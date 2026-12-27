package http

import "net/http"

// paymentCaptureSettings is what the browser needs to load the payment provider's hosted capture:
// the provider and its publishable (public, client-side) key. It comes from the BFF's configuration
// (PAYMENT_CAPTURE_*, services/self-service/bff/internal/config), which has already refused the
// mock in production unless it was allowed on purpose.
type paymentCaptureSettings struct {
	Provider       string `json:"provider"`
	PublishableKey string `json:"publishableKey"`
	// Mock is true for the mock capture, a stand-in that issues test tokens: the UI says so on the
	// page, and never offers it for any other provider.
	Mock bool `json:"mock"`
}

// EnablePaymentCapture sets the capture GET /api/payment/config tells the browser to load.
func (h *OrderHandler) EnablePaymentCapture(provider, publishableKey string) {
	h.capture = &paymentCaptureSettings{Provider: provider, PublishableKey: publishableKey, Mock: provider == "mock"}
}

// PaymentConfig answers GET /api/payment/config (authenticated like the rest of the checkout).
func (h *OrderHandler) PaymentConfig(w http.ResponseWriter, _ *http.Request) {
	if h.capture == nil {
		http.Error(w, "Payment capture is not configured", http.StatusServiceUnavailable)
		return
	}
	// The answer follows the deployment, not the user: a cache must not keep a previous one.
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, h.capture)
}
