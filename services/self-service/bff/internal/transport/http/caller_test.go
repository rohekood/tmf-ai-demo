package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"

	"tmf/services/self-service/bff/internal/auth"
)

// The ids and caller the ordering tests share: carts are UUIDs, and the caller is the user whose
// verified email resolves (party, then customer) to testCustomer.
const (
	testCartID   = "11111111-1111-4111-8111-111111111111"
	testItemID   = "22222222-2222-4222-8222-222222222222"
	testEmail    = "caller@example.test"
	testCustomer = "cust1"
)

// callerPeers answers the party and customer lookups that resolve the caller to testCustomer and
// hands every other RPC to next.
func callerPeers(next func(ctx context.Context, ex, key string, payload any, headers map[string]any) ([]byte, error)) func(ctx context.Context, ex, key string, payload any, headers map[string]any) ([]byte, error) {
	return func(ctx context.Context, ex, key string, payload any, headers map[string]any) ([]byte, error) {
		switch key {
		case queryPartySearch:
			return []byte(`[{"id":"party1"}]`), nil
		case queryCustomerSearch:
			return []byte(`[{"id":"` + testCustomer + `"}]`), nil
		}
		return next(ctx, ex, key, payload, headers)
	}
}

// asCaller attaches the verified email claim the auth middleware would put on the request.
func asCaller(req *http.Request) *http.Request {
	return req.WithContext(auth.ContextWithEmail(req.Context(), testEmail))
}

// serveAsCaller runs a request as the signed-in caller through mux.
func serveAsCaller(mux *http.ServeMux, method, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, asCaller(httptest.NewRequest(method, path, strings.NewReader(body))))
	return w
}

// ownCart answers the owner check that precedes a cart removal with an anonymous cart and hands
// every other RPC to next.
func ownCart(next func(ctx context.Context, ex, key string, payload any, headers map[string]any) ([]byte, error)) func(ctx context.Context, ex, key string, payload any, headers map[string]any) ([]byte, error) {
	return func(ctx context.Context, ex, key string, payload any, headers map[string]any) ([]byte, error) {
		if key == queryCartGet {
			return []byte(`{"id":"` + testCartID + `"}`), nil
		}
		return next(ctx, ex, key, payload, headers)
	}
}
