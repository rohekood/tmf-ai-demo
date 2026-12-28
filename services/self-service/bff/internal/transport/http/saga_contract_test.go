package http

import (
	"context"
	"net/http"
	"testing"

	"tmf/pkg/contract"
)

// The BFF (producer) half of the BFF -> POCV saga contracts. POCV's half is
// services/pocv/internal/adapter/handler/checkout_contract_test.go; both read the fixtures in
// testdata/contracts/saga. Here the real Checkout and GetSagaStatus handlers build the messages,
// so a key renamed, dropped or added in the BFF fails this test, and POCV's keeps parsing the
// fixture it always did.

func TestCheckoutSubmitContract_BFFPublishesTheFixtureShape(t *testing.T) {
	t.Run("approved checkout", func(t *testing.T) {
		s := newStub()
		w := s.post(s.handler(), checkoutBody)
		if w.Code != http.StatusAccepted {
			t.Fatalf("status = %d (%s)", w.Code, w.Body)
		}
		if len(s.published) != 1 || s.published[0] != cmdOrderCheckoutSubmit {
			t.Fatalf("published %v, want one %s", s.published, cmdOrderCheckoutSubmit)
		}
		contract.AssertSameShape(t, "saga/cmd.order.checkout.submit.json", s.pubPayld)
	})
	t.Run("referred checkout", func(t *testing.T) {
		s := newStub()
		s.credit = []byte(`{"decision":"referred","reasons":["ARREARS"]}`)
		if w := s.post(s.handler(), checkoutBody); w.Code != http.StatusAccepted {
			t.Fatalf("status = %d (%s)", w.Code, w.Body)
		}
		contract.AssertSameShape(t, "saga/cmd.order.checkout.submit.referred.json", s.pubPayld)
	})
}

func TestSagaGetContract_BFFQueriesBySagaID(t *testing.T) {
	var asked any
	client := &MockRPCClient{CallRPCFunc: callerPeers(func(_ context.Context, _, key string, payload any, _ map[string]any) ([]byte, error) {
		if key != queryPocvSagaGet {
			t.Errorf("routing key = %q, want %q", key, queryPocvSagaGet)
		}
		asked = payload
		return []byte(`{"error":"saga not found"}`), nil
	})}
	mux := http.NewServeMux()
	NewOrderHandler(client).RegisterRoutes(mux)

	serveAsCaller(mux, "GET", "/api/orders/saga/5b9f0d0e-6a53-4c8e-9f55-0e0b3a8e7a11", "")

	if asked == nil {
		t.Fatal("the BFF never queried POCV")
	}
	contract.AssertSameShape(t, "saga/query.pocv.saga.get.json", asked)
}
