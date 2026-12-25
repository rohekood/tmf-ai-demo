package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"
)

// completedSagaFixture is shared with the POCV reply test and the UI test
// (services/demo-ui/docs/contracts): POCV produces this body for a COMPLETED
// saga, the BFF must forward it untouched, and OrderStatusPage reads orderId
// from it to redirect to the confirmation page.
const completedSagaFixture = "../../../../docs/contracts/saga-status-completed.json"

func TestOrderHandler_GetSagaStatus_ForwardsOrderIDOfCompletedSaga(t *testing.T) {
	fixture, err := os.ReadFile(completedSagaFixture)
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]any
	if err := json.Unmarshal(fixture, &want); err != nil {
		t.Fatal(err)
	}
	sagaID := want["id"].(string)

	client := &MockRPCClient{CallRPCFunc: func(_ context.Context, _, routingKey string, payload any, _ map[string]any) ([]byte, error) {
		if routingKey != queryPocvSagaGet {
			t.Errorf("routing key = %q, want %q", routingKey, queryPocvSagaGet)
		}
		if payload.(map[string]string)["sagaId"] != sagaID {
			t.Errorf("query payload = %v, want sagaId %s", payload, sagaID)
		}
		return fixture, nil
	}}
	mux := http.NewServeMux()
	NewOrderHandler(client).RegisterRoutes(mux)

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/orders/saga/"+sagaID, nil))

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
	fixture, err := os.ReadFile("../../../../docs/contracts/saga-status-failed-rejected.json")
	if err != nil {
		t.Fatal(err)
	}
	client := &MockRPCClient{CallRPCFunc: func(context.Context, string, string, any, map[string]any) ([]byte, error) {
		return fixture, nil
	}}
	mux := http.NewServeMux()
	NewOrderHandler(client).RegisterRoutes(mux)

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/orders/saga/5b9f0d0e-6a53-4c8e-9f55-0e0b3a8e7a33", nil))

	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || got["failureReason"] != "CREDIT_REVIEW_REJECTED" || got["status"] != "FAILED" {
		t.Errorf("status %d body %s", w.Code, w.Body)
	}
}
