package http

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// qualCustomerRun posts body to /api/qualification/check (as the signed-in caller or anonymously)
// with the supplied peer RPC behaviour, and returns the recorder and the published command
// payload (nil when nothing was published).
func qualCustomerRun(t *testing.T, signedIn bool, body string, peers func(ctx context.Context, ex, key string, payload any, headers map[string]any) ([]byte, error)) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	mock := &MockRPCClient{}
	var published map[string]any
	mock.PublishCommandFunc = func(_ context.Context, _, _ string, payload any) error {
		published, _ = payload.(map[string]any)
		return nil
	}
	mock.CallRPCFunc = func(ctx context.Context, ex, key string, payload any, headers map[string]any) ([]byte, error) {
		if key == queryQualSessionGet {
			p := payload.(map[string]string)
			return []byte(`{"id":"` + p["sessionId"] + `","status":"Qualified","qualifiedOffers":[]}`), nil
		}
		return peers(ctx, ex, key, payload, headers)
	}
	req := httptest.NewRequest("POST", "/api/qualification/check", strings.NewReader(body))
	if signedIn {
		req = asCaller(req)
	}
	w := httptest.NewRecorder()
	NewOrderHandler(mock).CheckQualification(w, req)
	return w, published
}

func noPeers(context.Context, string, string, any, map[string]any) ([]byte, error) {
	return nil, errors.New("unexpected peer call")
}

func TestCheckQualification_CustomerFromToken(t *testing.T) {
	t.Run("signed in: the token's customer replaces the body value", func(t *testing.T) {
		w, published := qualCustomerRun(t, true, `{"customerId":"someone-else"}`, callerPeers(noPeers))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", w.Code)
		}
		if published["customerId"] != testCustomer {
			t.Fatalf("customerId = %v, want %q", published["customerId"], testCustomer)
		}
	})

	t.Run("signed in without a body customerId: the token's customer is added", func(t *testing.T) {
		_, published := qualCustomerRun(t, true, `{"address":{}}`, callerPeers(noPeers))
		if published["customerId"] != testCustomer {
			t.Fatalf("customerId = %v, want %q", published["customerId"], testCustomer)
		}
	})

	t.Run("anonymous: a body customerId is dropped", func(t *testing.T) {
		w, published := qualCustomerRun(t, false, `{"customerId":"victim","address":{}}`, noPeers)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", w.Code)
		}
		if _, present := published["customerId"]; present {
			t.Fatalf("customerId = %v, want it dropped", published["customerId"])
		}
		if _, present := published["address"]; !present {
			t.Fatal("other body fields must still be forwarded")
		}
	})

	t.Run("signed in with no customer yet: a body customerId is dropped", func(t *testing.T) {
		peers := func(_ context.Context, _, key string, _ any, _ map[string]any) ([]byte, error) {
			if key == queryPartySearch {
				return []byte(`[]`), nil
			}
			return nil, errors.New("unexpected peer call")
		}
		w, published := qualCustomerRun(t, true, `{"customerId":"victim"}`, peers)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", w.Code)
		}
		if _, present := published["customerId"]; present {
			t.Fatalf("customerId = %v, want it dropped", published["customerId"])
		}
	})

	t.Run("signed in but the customer lookup fails: answered, nothing published", func(t *testing.T) {
		peers := func(context.Context, string, string, any, map[string]any) ([]byte, error) {
			return nil, errors.New("boom")
		}
		w, published := qualCustomerRun(t, true, `{"customerId":"victim"}`, peers)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", w.Code)
		}
		if published != nil {
			t.Fatalf("published %v, want nothing", published)
		}
	})
}
