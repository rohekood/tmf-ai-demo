package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
)

// completedSagaFixture is shared with the POCV reply test and the UI test
// (services/self-service/docs/contracts): POCV produces this body for a COMPLETED
// saga, the BFF must forward it untouched, and OrderStatusPage reads orderId
// from it to redirect to the confirmation page.
const completedSagaFixture = "../../../../docs/contracts/saga-status-completed.json"

func TestOrderHandler_GetSagaStatus_ForwardsOrderIDOfCompletedSaga(t *testing.T) {
	fixture := ownedBy(t, completedSagaFixture, testCustomer)
	var want map[string]any
	if err := json.Unmarshal(fixture, &want); err != nil {
		t.Fatal(err)
	}
	sagaID := want["id"].(string)

	client := &MockRPCClient{CallRPCFunc: callerPeers(func(_ context.Context, _, routingKey string, payload any, _ map[string]any) ([]byte, error) {
		if routingKey != queryPocvSagaGet {
			t.Errorf("routing key = %q, want %q", routingKey, queryPocvSagaGet)
		}
		if payload.(map[string]string)["sagaId"] != sagaID {
			t.Errorf("query payload = %v, want sagaId %s", payload, sagaID)
		}
		return fixture, nil
	})}
	mux := http.NewServeMux()
	NewOrderHandler(client).RegisterRoutes(mux)

	w := serveAsCaller(mux, "GET", "/api/orders/saga/"+sagaID, "")

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body)
	}
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("BFF changed the POCV saga body\n got: %s\nwant: %s", w.Body, fixture)
	}
	if got["orderId"] != want["orderId"] || got["orderId"] == "" {
		t.Errorf("orderId = %v, want %v", got["orderId"], want["orderId"])
	}
}

// A FAILED saga's reason (failureReason, from POCV) reaches the UI untouched, next to the history.
func TestOrderHandler_GetSagaStatus_ForwardsTheFailureReasonOfAFailedSaga(t *testing.T) {
	fixture := ownedBy(t, "../../../../docs/contracts/saga-status-failed-rejected.json", testCustomer)
	client := &MockRPCClient{CallRPCFunc: callerPeers(func(context.Context, string, string, any, map[string]any) ([]byte, error) {
		return fixture, nil
	})}
	mux := http.NewServeMux()
	NewOrderHandler(client).RegisterRoutes(mux)

	w := serveAsCaller(mux, "GET", "/api/orders/saga/5b9f0d0e-6a53-4c8e-9f55-0e0b3a8e7a33", "")

	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || got["failureReason"] != "CREDIT_REVIEW_REJECTED" || got["status"] != "FAILED" {
		t.Errorf("status %d body %s", w.Code, w.Body)
	}
}

// A declined payment's decline code (declineReason, from POCV) reaches the UI untouched too.
func TestOrderHandler_GetSagaStatus_ForwardsTheDeclineReasonOfAFailedSaga(t *testing.T) {
	fixture := ownedBy(t, "../../../../docs/contracts/saga-status-failed-payment-declined.json", testCustomer)
	client := &MockRPCClient{CallRPCFunc: callerPeers(func(context.Context, string, string, any, map[string]any) ([]byte, error) {
		return fixture, nil
	})}
	mux := http.NewServeMux()
	NewOrderHandler(client).RegisterRoutes(mux)

	w := serveAsCaller(mux, "GET", "/api/orders/saga/7c1a2b3c-6a53-4c8e-9f55-0e0b3a8e7a55", "")

	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || got["failureReason"] != "PAYMENT_FAILED" || got["declineReason"] != "AmountAboveThreshold" {
		t.Errorf("status %d body %s", w.Code, w.Body)
	}
}

// ownedBy reads a saga fixture and names customerID as the customer of its cart snapshot, as POCV's
// saga payload does for a real checkout.
func ownedBy(t *testing.T, path, customerID string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saga map[string]any
	if err := json.Unmarshal(raw, &saga); err != nil {
		t.Fatal(err)
	}
	payload, _ := saga["payload"].(map[string]any)
	payload["customerId"] = customerID
	out, err := json.Marshal(saga)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// The saga's status (and its failureReason, the credit review outcome) is the customer's own:
// another customer, a saga without a customer and a caller with no customer all get 404, the same
// answer as an unknown saga id, and the saga body is never written.
func TestOrderHandler_GetSagaStatus_IsReadableOnlyByTheSagasCustomer(t *testing.T) {
	rejected := "../../../../docs/contracts/saga-status-failed-rejected.json"
	cases := map[string]struct {
		saga     []byte
		peers    func(next func(context.Context, string, string, any, map[string]any) ([]byte, error)) func(context.Context, string, string, any, map[string]any) ([]byte, error)
		wantCode int
		wantLeak bool
	}{
		"the saga's customer":       {ownedBy(t, rejected, testCustomer), callerPeers, http.StatusOK, true},
		"another customer":          {ownedBy(t, rejected, "someone-else"), callerPeers, http.StatusNotFound, false},
		"a saga with no customer":   {ownedBy(t, rejected, ""), callerPeers, http.StatusNotFound, false},
		"a caller with no customer": {ownedBy(t, rejected, testCustomer), noCustomerPeers, http.StatusNotFound, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			client := &MockRPCClient{CallRPCFunc: tc.peers(func(context.Context, string, string, any, map[string]any) ([]byte, error) {
				return tc.saga, nil
			})}
			mux := http.NewServeMux()
			NewOrderHandler(client).RegisterRoutes(mux)

			w := serveAsCaller(mux, "GET", "/api/orders/saga/11111111-1111-4111-8111-111111111111", "")

			if w.Code != tc.wantCode || strings.Contains(w.Body.String(), "CREDIT_REVIEW_REJECTED") != tc.wantLeak {
				t.Errorf("status %d body %s", w.Code, w.Body)
			}
		})
	}
}

// noCustomerPeers resolves the caller's party but finds no customer for it.
func noCustomerPeers(next func(context.Context, string, string, any, map[string]any) ([]byte, error)) func(context.Context, string, string, any, map[string]any) ([]byte, error) {
	return func(ctx context.Context, ex, key string, payload any, headers map[string]any) ([]byte, error) {
		switch key {
		case queryPartySearch:
			return []byte(`[{"id":"party1"}]`), nil
		case queryCustomerSearch:
			return []byte(`[]`), nil
		}
		return next(ctx, ex, key, payload, headers)
	}
}

func TestOrderHandler_GetSagaStatus_RequiresAVerifiedCaller(t *testing.T) {
	mux := http.NewServeMux()
	NewOrderHandler(&MockRPCClient{}).RegisterRoutes(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/orders/saga/11111111-1111-4111-8111-111111111111", nil))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status %d, want 401", w.Code)
	}
}

// Only the decline codes the billing contract names reach the customer: an unlisted code (a new
// provider code, an internal one) is dropped from declineReason and from the history entries, and
// the rest of the body is forwarded unchanged.
func TestOrderHandler_GetSagaStatus_DropsADeclineReasonTheContractDoesNotName(t *testing.T) {
	fixture := ownedBy(t, "../../../../docs/contracts/saga-status-failed-payment-declined.json", testCustomer)
	for _, code := range []string{"AmountAboveThreshold", "PaymentMethodDeclined", "InvalidAmount", "InvalidRequest",
		"BillingAccountNotFound", "BillingAccountNotActive", "SagaVoided", "IdempotencyKeyReused",
		"PaymentMethodMissing", "PaymentMethodInvalid", "GatewayShardDown7", ""} {
		t.Run(code, func(t *testing.T) {
			var saga map[string]any
			if err := json.Unmarshal(fixture, &saga); err != nil {
				t.Fatal(err)
			}
			saga["declineReason"] = code
			saga["history"].([]any)[0].(map[string]any)["declineReason"] = code
			body, _ := json.Marshal(saga)
			client := &MockRPCClient{CallRPCFunc: callerPeers(func(context.Context, string, string, any, map[string]any) ([]byte, error) {
				return body, nil
			})}
			mux := http.NewServeMux()
			NewOrderHandler(client).RegisterRoutes(mux)
			w := serveAsCaller(mux, "GET", "/api/orders/saga/7c1a2b3c-6a53-4c8e-9f55-0e0b3a8e7a55", "")

			var got map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			_, known := knownDeclineReasons[code]
			_, top := got["declineReason"]
			_, inHistory := got["history"].([]any)[0].(map[string]any)["declineReason"]
			if w.Code != http.StatusOK || top != known || inHistory != known {
				t.Fatalf("code %q known=%v: status %d, top %v, history %v, body %s", code, known, w.Code, top, inHistory, w.Body)
			}
			if known && got["declineReason"] != code {
				t.Errorf("declineReason = %v, want %q", got["declineReason"], code)
			}
			if got["failureReason"] != "PAYMENT_FAILED" || got["status"] != "FAILED" || got["cartId"] != "cart-2" {
				t.Errorf("rest of the body changed: %s", w.Body)
			}
		})
	}
}

func TestAllowListDeclineReasons_LeavesOtherBodiesUntouched(t *testing.T) {
	for _, body := range []string{`not json`, `[1]`, `{"history":"x","declineReason":"SagaVoided"}`,
		`{"history":[{"event":"a"}],"status":"FAILED"}`, `{"declineReason":"SagaVoided"}`} {
		if got := string(allowListDeclineReasons([]byte(body))); got != body {
			t.Errorf("allowListDeclineReasons(%s) = %s", body, got)
		}
	}
	if got := string(allowListDeclineReasons([]byte(`{"declineReason":7,"history":"x"}`))); got != `{"history":"x"}` {
		t.Errorf("a non-string declineReason is dropped, got %s", got)
	}
}
