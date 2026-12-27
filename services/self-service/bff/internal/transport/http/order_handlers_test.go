package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestOrderHandler_CheckQualification(t *testing.T) {
	mockClient := &MockRPCClient{}
	handler := NewOrderHandler(mockClient)

	t.Run("Success", func(t *testing.T) {
		var publishedExchange string
		var publishedRoutingKey string
		var publishedPayload any

		mockClient.PublishCommandFunc = func(ctx context.Context, exchange, routingKey string, payload any) error {
			publishedExchange = exchange
			publishedRoutingKey = routingKey
			publishedPayload = payload
			return nil
		}

		var queriedRoutingKey string
		mockClient.CallRPCFunc = func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			queriedRoutingKey = routingKey
			p := payload.(map[string]string)
			return []byte(`{"id":"` + p["sessionId"] + `","status":"Qualified","qualifiedOffers":[{"offeringId":"o1","offeringName":"Fiber","price":{"amount":10,"currency":"EUR","taxIncluded":true},"eligibility":"QUALIFIED"}]}`), nil
		}

		req := httptest.NewRequest("POST", "/api/qualification/check", strings.NewReader(`{"partyId":"p1"}`))
		w := httptest.NewRecorder()
		handler.CheckQualification(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("Expected status OK, got %v", w.Code)
		}
		if publishedExchange != orderExchange {
			t.Errorf("Expected exchange %q, got %q", orderExchange, publishedExchange)
		}
		if publishedRoutingKey != cmdQualEligibilityCheck {
			t.Errorf("Expected routing key %q, got %q", cmdQualEligibilityCheck, publishedRoutingKey)
		}
		if queriedRoutingKey != queryQualSessionGet {
			t.Errorf("Expected query routing key %q, got %q", queryQualSessionGet, queriedRoutingKey)
		}

		var resp qualificationResult
		if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
			t.Fatalf("Failed to decode response: %v", err)
		}
		if resp.SessionID == "" {
			t.Fatal("Expected non-empty sessionId in response")
		}
		if resp.Status != "Qualified" {
			t.Errorf("Expected status Qualified, got %q", resp.Status)
		}
		if len(resp.QualifiedOffers) == 0 {
			t.Error("Expected qualifiedOffers in response")
		}

		payloadMap, ok := publishedPayload.(map[string]any)
		if !ok {
			t.Fatalf("Published payload is not map[string]any: %T", publishedPayload)
		}
		if payloadMap["sessionId"] != resp.SessionID {
			t.Errorf("Expected published sessionId %q, got %v", resp.SessionID, payloadMap["sessionId"])
		}
	})

	t.Run("PollsUntilSessionReady", func(t *testing.T) {
		mockClient.PublishCommandFunc = func(ctx context.Context, exchange, routingKey string, payload any) error {
			return nil
		}
		// First lookups reply with the not-ready error payload, then a session.
		calls := 0
		mockClient.CallRPCFunc = func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			calls++
			if calls < 3 {
				return []byte(`{"error":"session not found"}`), nil
			}
			// null offers must be normalised to [] for the UI.
			return []byte(`{"id":"s1","status":"Unqualified","qualifiedOffers":null}`), nil
		}

		req := httptest.NewRequest("POST", "/api/qualification/check", strings.NewReader(`{"partyId":"p1"}`))
		w := httptest.NewRecorder()
		handler.CheckQualification(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("Expected status OK, got %v", w.Code)
		}
		if calls < 3 {
			t.Errorf("Expected at least 3 lookup attempts, got %d", calls)
		}
		var resp qualificationResult
		if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
			t.Fatalf("Failed to decode response: %v", err)
		}
		if resp.Status != "Unqualified" {
			t.Errorf("Expected status Unqualified, got %q", resp.Status)
		}
		// Empty offers must serialize as [] rather than null for the UI.
		if string(resp.QualifiedOffers) != "[]" {
			t.Errorf("Expected empty offers array, got %q", string(resp.QualifiedOffers))
		}
	})

	t.Run("LookupError", func(t *testing.T) {
		mockClient.PublishCommandFunc = func(ctx context.Context, exchange, routingKey string, payload any) error {
			return nil
		}
		mockClient.CallRPCFunc = func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			return nil, errors.New("rpc transport error")
		}
		req := httptest.NewRequest("POST", "/api/qualification/check", strings.NewReader(`{"partyId":"p1"}`))
		w := httptest.NewRecorder()
		handler.CheckQualification(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Errorf("Expected status InternalServerError, got %v", w.Code)
		}
	})

	t.Run("LookupTimeout", func(t *testing.T) {
		mockClient.PublishCommandFunc = func(ctx context.Context, exchange, routingKey string, payload any) error {
			return nil
		}
		mockClient.CallRPCFunc = func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			return nil, context.DeadlineExceeded
		}
		req := httptest.NewRequest("POST", "/api/qualification/check", strings.NewReader(`{"partyId":"p1"}`))
		w := httptest.NewRecorder()
		handler.CheckQualification(w, req)
		if w.Code != http.StatusGatewayTimeout {
			t.Errorf("Expected status GatewayTimeout, got %v", w.Code)
		}
	})

	t.Run("MalformedSessionResponse", func(t *testing.T) {
		mockClient.PublishCommandFunc = func(ctx context.Context, exchange, routingKey string, payload any) error {
			return nil
		}
		mockClient.CallRPCFunc = func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			return []byte(`not json`), nil
		}
		req := httptest.NewRequest("POST", "/api/qualification/check", strings.NewReader(`{"partyId":"p1"}`))
		w := httptest.NewRecorder()
		handler.CheckQualification(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Errorf("Expected status InternalServerError, got %v", w.Code)
		}
	})

	t.Run("InvalidBody", func(t *testing.T) {
		// Reset the lookup to a successful session for the remaining subtests.
		mockClient.CallRPCFunc = func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			return []byte(`{"id":"s1","status":"Qualified","qualifiedOffers":[]}`), nil
		}
		req := httptest.NewRequest("POST", "/api/qualification/check", strings.NewReader(`invalid json`))
		w := httptest.NewRecorder()
		handler.CheckQualification(w, req)
		if w.Code != http.StatusBadRequest {
			t.Errorf("Expected status BadRequest, got %v", w.Code)
		}
	})

	t.Run("PublishError", func(t *testing.T) {
		mockClient.PublishCommandFunc = func(ctx context.Context, exchange, routingKey string, payload any) error {
			return errors.New("publish error")
		}
		req := httptest.NewRequest("POST", "/api/qualification/check", strings.NewReader(`{"partyId":"p1"}`))
		w := httptest.NewRecorder()
		handler.CheckQualification(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Errorf("Expected status InternalServerError, got %v", w.Code)
		}
	})

	t.Run("PublishTimeout", func(t *testing.T) {
		mockClient.PublishCommandFunc = func(ctx context.Context, exchange, routingKey string, payload any) error {
			return context.DeadlineExceeded
		}
		req := httptest.NewRequest("POST", "/api/qualification/check", strings.NewReader(`{"address":{"street":"Main St"},"customerId":"c1"}`))
		w := httptest.NewRecorder()
		handler.CheckQualification(w, req)
		if w.Code != http.StatusGatewayTimeout {
			t.Errorf("Expected status GatewayTimeout, got %v", w.Code)
		}
	})
}

func TestOrderHandler_awaitQualificationResult_ContextDeadline(t *testing.T) {
	mockClient := &MockRPCClient{}
	handler := NewOrderHandler(mockClient)

	// Always reply "not ready" so the poll loop keeps waiting until the
	// caller's context deadline elapses between ticks.
	mockClient.CallRPCFunc = func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
		return []byte(`{"error":"session not found"}`), nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, err := handler.awaitQualificationResult(ctx, "s1", nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Expected context deadline exceeded, got %v", err)
	}
}

func TestOrderHandler_GetQualificationSession(t *testing.T) {
	mockClient := &MockRPCClient{}
	handler := NewOrderHandler(mockClient)
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)

	t.Run("Success", func(t *testing.T) {
		mockClient.CallRPCFunc = func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			if routingKey != queryQualSessionGet {
				t.Errorf("Unexpected routing key: %s", routingKey)
			}
			p, ok := payload.(map[string]string)
			if !ok {
				t.Errorf("Expected payload to be map[string]string")
			}
			if p["sessionId"] != "sess1" {
				t.Errorf("Expected payload sessionId=sess1, got %v", p)
			}
			return []byte(`{"sessionId":"sess1", "status":"qualified"}`), nil
		}

		req := httptest.NewRequest("GET", "/api/qualification/session/sess1", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("Expected status OK, got %v", w.Code)
		}
	})

	t.Run("RPCError_ReturnsInternalServerError", func(t *testing.T) {
		mockClient.CallRPCFunc = func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			return nil, errors.New("not found or expired")
		}
		req := httptest.NewRequest("GET", "/api/qualification/session/sess1", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Errorf("Expected status InternalServerError, got %v", w.Code)
		}
		if !strings.Contains(w.Body.String(), "Failed to get qualification session") {
			t.Errorf("Expected body to contain qualification session failure message, got %s", w.Body.String())
		}
	})

	t.Run("EmptySessionId_ReturnsBadRequest", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/api/qualification/session/", nil)
		w := httptest.NewRecorder()
		// Call the handler directly with an empty path value to test the validation
		handler.GetQualificationSession(w, req)
		if w.Code != http.StatusBadRequest {
			t.Errorf("Expected status BadRequest for empty session ID, got %v", w.Code)
		}
	})
}

func TestOrderHandler_AddCartItem(t *testing.T) {
	// The caller resolves to cust1; the cart service knows no cart yet unless a case says otherwise.
	cartReply := []byte(`{"error":"cart not found","code":"NOT_FOUND"}`)
	mockClient := &MockRPCClient{CallRPCFunc: callerPeers(func(context.Context, string, string, any, map[string]any) ([]byte, error) {
		return cartReply, nil
	})}
	handler := NewOrderHandler(mockClient)
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)

	t.Run("Success", func(t *testing.T) {
		mockClient.PublishCommandFunc = func(ctx context.Context, exchange, routingKey string, payload any) error {
			if exchange != cartExchange {
				t.Errorf("Expected exchange %q, got %q", cartExchange, exchange)
			}
			if routingKey != cmdCartItemAdd {
				t.Errorf("Expected routing key %q, got %q", cmdCartItemAdd, routingKey)
			}
			payloadMap, ok := payload.(map[string]any)
			if !ok {
				t.Errorf("Expected payload map[string]any, got %T", payload)
				return nil
			}
			if payloadMap["cartId"] != "11111111-1111-4111-8111-111111111111" {
				t.Errorf("Expected payload cartId 11111111-1111-4111-8111-111111111111, got %v", payloadMap["cartId"])
			}
			return nil
		}

		req := asCaller(httptest.NewRequest("POST", "/api/cart/items", strings.NewReader(`{"cartId":"11111111-1111-4111-8111-111111111111", "offerId":"o1"}`)))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("Expected status OK, got %v", w.Code)
		}

		var resp map[string]string
		if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
			t.Fatalf("Failed to decode response: %v", err)
		}
		if resp["cartId"] != "11111111-1111-4111-8111-111111111111" {
			t.Errorf("Expected response cartId 11111111-1111-4111-8111-111111111111, got %v", resp["cartId"])
		}
	})

	// The customer rides on cmd.cart.item.add unchanged: the cart records it and Pricing prices by it.
	t.Run("ForwardsTheCustomer", func(t *testing.T) {
		var got map[string]any
		mockClient.PublishCommandFunc = func(ctx context.Context, exchange, routingKey string, payload any) error {
			got, _ = payload.(map[string]any)
			return nil
		}
		req := asCaller(httptest.NewRequest("POST", "/api/cart/items", strings.NewReader(`{"cartId":"11111111-1111-4111-8111-111111111111","offeringId":"o1","quantity":1,"customerId":"cust1"}`)))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("Expected status OK, got %v", w.Code)
		}
		if got["customerId"] != "cust1" {
			t.Errorf("Expected customerId cust1 on the command, got %v", got["customerId"])
		}
	})

	t.Run("InvalidBody", func(t *testing.T) {
		req := asCaller(httptest.NewRequest("POST", "/api/cart/items", strings.NewReader(`invalid json`)))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Errorf("Expected status BadRequest, got %v", w.Code)
		}
	})

	t.Run("PublishError", func(t *testing.T) {
		mockClient.PublishCommandFunc = func(ctx context.Context, exchange, routingKey string, payload any) error {
			return errors.New("publish error")
		}
		req := asCaller(httptest.NewRequest("POST", "/api/cart/items", strings.NewReader(`{"offerId":"o1"}`)))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Errorf("Expected status InternalServerError, got %v", w.Code)
		}
	})
}

func TestOrderHandler_GetCart(t *testing.T) {
	mockClient := &MockRPCClient{}
	handler := NewOrderHandler(mockClient)
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)

	t.Run("Success", func(t *testing.T) {
		mockClient.CallRPCFunc = callerPeers(func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			if exchange != cartExchange {
				t.Errorf("Expected exchange %q, got %q", cartExchange, exchange)
			}
			if routingKey != queryCartGet {
				t.Errorf("Expected routing key %q, got %q", queryCartGet, routingKey)
			}
			// Verify payload contains cartId key
			if p, ok := payload.(map[string]string); ok {
				if p["cartId"] == "" {
					t.Error("Expected cartId in payload")
				}
			}
			return []byte(`{"id":"11111111-1111-4111-8111-111111111111"}`), nil
		})

		req := asCaller(httptest.NewRequest("GET", "/api/cart/11111111-1111-4111-8111-111111111111", nil))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("Expected status OK, got %v", w.Code)
		}
	})

	t.Run("RPCError", func(t *testing.T) {
		mockClient.CallRPCFunc = callerPeers(func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			return nil, errors.New("rpc error")
		})
		req := asCaller(httptest.NewRequest("GET", "/api/cart/11111111-1111-4111-8111-111111111111", nil))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Errorf("Expected status InternalServerError, got %v", w.Code)
		}
	})
}

func TestOrderHandler_RemoveCartItem(t *testing.T) {
	mockClient := &MockRPCClient{}
	handler := NewOrderHandler(mockClient)
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)

	t.Run("Success", func(t *testing.T) {
		mockClient.CallRPCFunc = callerPeers(ownCart(func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			if exchange != cartExchange {
				t.Errorf("Expected exchange %q, got %q", cartExchange, exchange)
			}
			if routingKey != cmdCartItemRemove {
				t.Errorf("Expected routing key %q, got %q", cmdCartItemRemove, routingKey)
			}
			return []byte(`{"cartId":"11111111-1111-4111-8111-111111111111","itemId":"22222222-2222-4222-8222-222222222222","status":"removed"}`), nil
		}))

		req := asCaller(httptest.NewRequest("DELETE", "/api/cart/11111111-1111-4111-8111-111111111111/items/22222222-2222-4222-8222-222222222222", nil))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)

		if w.Code != http.StatusNoContent {
			t.Errorf("Expected status NoContent, got %v", w.Code)
		}
	})

	t.Run("UnknownCartReplyIs404", func(t *testing.T) {
		mockClient.CallRPCFunc = callerPeers(ownCart(func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			return []byte(`{"error":"cart not found","code":"NOT_FOUND"}`), nil
		}))
		req := asCaller(httptest.NewRequest("DELETE", "/api/cart/11111111-1111-4111-8111-111111111111/items/22222222-2222-4222-8222-222222222222", nil))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Errorf("Expected status NotFound, got %v", w.Code)
		}
		if !strings.Contains(w.Body.String(), "cart not found") {
			t.Errorf("Expected the cart's error text, got %s", w.Body.String())
		}
	})

	t.Run("TimeoutIs504", func(t *testing.T) {
		mockClient.CallRPCFunc = callerPeers(ownCart(func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			return nil, context.DeadlineExceeded
		}))
		req := asCaller(httptest.NewRequest("DELETE", "/api/cart/11111111-1111-4111-8111-111111111111/items/22222222-2222-4222-8222-222222222222", nil))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusGatewayTimeout {
			t.Errorf("Expected status GatewayTimeout, got %v", w.Code)
		}
	})

	t.Run("RPCError", func(t *testing.T) {
		mockClient.CallRPCFunc = callerPeers(ownCart(func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			return nil, errors.New("rpc error")
		}))
		req := asCaller(httptest.NewRequest("DELETE", "/api/cart/11111111-1111-4111-8111-111111111111/items/22222222-2222-4222-8222-222222222222", nil))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Errorf("Expected status InternalServerError, got %v", w.Code)
		}
	})
}

func TestOrderHandler_Checkout(t *testing.T) {
	// Credit pre-check peers (credit_precheck_test.go covers it): the cart and customer facts and
	// an approval, so these cases exercise the checkout itself.
	mockClient := &MockRPCClient{CallRPCFunc: callerPeers(func(_ context.Context, _, key string, _ any, _ map[string]any) ([]byte, error) {
		if key == cmdCreditCheckAssess {
			return []byte(`{"decision":"approved","reasons":[]}`), nil
		}
		if key == queryCartGet {
			return []byte(`{"id":"11111111-1111-4111-8111-111111111111","customerId":"cust1"}`), nil
		}
		return []byte(`{}`), nil
	})}
	handler := NewOrderHandler(mockClient)
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)

	t.Run("Success_Returns202WithSagaIdAndCartId", func(t *testing.T) {
		var publishedRoutingKey string
		var publishedPayload any
		mockClient.PublishCommandFunc = func(ctx context.Context, exchange, routingKey string, payload any) error {
			publishedRoutingKey = routingKey
			publishedPayload = payload
			return nil
		}

		req := asCaller(httptest.NewRequest("POST", "/api/orders/checkout", strings.NewReader(`{"cartId":"11111111-1111-4111-8111-111111111111","customerId":"cust1","paymentDetails":{"token":"tok_mock_visa_4242"}}`)))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)

		if w.Code != http.StatusAccepted {
			t.Errorf("Expected status Accepted, got %v", w.Code)
		}
		if publishedRoutingKey != cmdOrderCheckoutSubmit {
			t.Errorf("Expected routing key %s, got %s", cmdOrderCheckoutSubmit, publishedRoutingKey)
		}

		// Response must contain sagaId, status="PENDING", cartId
		var resp map[string]any
		if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
			t.Fatalf("Failed to decode response: %v", err)
		}
		if resp["status"] != "PENDING" {
			t.Errorf("Expected status PENDING, got %v", resp["status"])
		}
		if resp["cartId"] != "11111111-1111-4111-8111-111111111111" {
			t.Errorf("Expected cartId 11111111-1111-4111-8111-111111111111, got %v", resp["cartId"])
		}
		sagaID, ok := resp["sagaId"].(string)
		if !ok || sagaID == "" {
			t.Errorf("Expected non-empty sagaId, got %v", resp["sagaId"])
		}

		// Verify sagaId was forwarded in the published payload
		payloadMap, ok := publishedPayload.(map[string]any)
		if !ok {
			t.Fatalf("Published payload is not a map: %T", publishedPayload)
		}
		if payloadMap["sagaId"] != sagaID {
			t.Errorf("Expected sagaId %s in published payload, got %v", sagaID, payloadMap["sagaId"])
		}
	})

	t.Run("InvalidBody", func(t *testing.T) {
		req := asCaller(httptest.NewRequest("POST", "/api/orders/checkout", strings.NewReader(`invalid json`)))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Errorf("Expected status BadRequest, got %v", w.Code)
		}
	})

	t.Run("MissingCartId_Returns400", func(t *testing.T) {
		req := asCaller(httptest.NewRequest("POST", "/api/orders/checkout", strings.NewReader(`{"customerId":"cust1"}`)))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Errorf("Expected status BadRequest, got %v", w.Code)
		}
	})

	t.Run("PublishError_Returns500", func(t *testing.T) {
		mockClient.PublishCommandFunc = func(ctx context.Context, exchange, routingKey string, payload any) error {
			return errors.New("publish error")
		}
		req := asCaller(httptest.NewRequest("POST", "/api/orders/checkout", strings.NewReader(`{"cartId":"11111111-1111-4111-8111-111111111111","customerId":"cust1","paymentDetails":{"token":"tok_mock_visa_4242"}}`)))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Errorf("Expected status InternalServerError, got %v", w.Code)
		}
	})
}

func TestOrderHandler_GetSagaStatus(t *testing.T) {
	mockClient := &MockRPCClient{}
	handler := NewOrderHandler(mockClient)
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)

	t.Run("Success_ReturnsSagaStatus", func(t *testing.T) {
		var capturedRoutingKey string
		var capturedPayload any
		mockClient.CallRPCFunc = callerPeers(func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			capturedRoutingKey = routingKey
			capturedPayload = payload
			return []byte(`{"id":"saga1","status":"COMPLETED","currentStep":"ORDER_CREATION","payload":{"customerId":"cust1"}}`), nil
		})

		req := asCaller(httptest.NewRequest("GET", "/api/orders/saga/11111111-1111-4111-8111-111111111111", nil))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("Expected status OK, got %v", w.Code)
		}
		if capturedRoutingKey != queryPocvSagaGet {
			t.Errorf("Expected routing key %s, got %s", queryPocvSagaGet, capturedRoutingKey)
		}

		// POCV decodes the query key "sagaId"
		payloadMap, ok := capturedPayload.(map[string]string)
		if !ok {
			t.Fatalf("Unexpected payload type: %T", capturedPayload)
		}
		if payloadMap["sagaId"] != "11111111-1111-4111-8111-111111111111" {
			t.Errorf("Expected sagaId 11111111-1111-4111-8111-111111111111, got %v", payloadMap["sagaId"])
		}
		if _, hasID := payloadMap["id"]; hasID {
			t.Error("Payload must not use the legacy id key")
		}
	})

	t.Run("UnknownSaga_Returns404", func(t *testing.T) {
		mockClient.CallRPCFunc = callerPeers(func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			return []byte(`{"error":"saga not found"}`), nil
		})
		req := asCaller(httptest.NewRequest("GET", "/api/orders/saga/11111111-1111-4111-8111-111111111111", nil))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Errorf("Expected status NotFound, got %v", w.Code)
		}
	})

	t.Run("NonJSONReply_CannotBeVerified", func(t *testing.T) {
		mockClient.CallRPCFunc = callerPeers(func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			return []byte(`not json`), nil
		})
		req := asCaller(httptest.NewRequest("GET", "/api/orders/saga/11111111-1111-4111-8111-111111111111", nil))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), "not json") {
			t.Errorf("Expected a sanitised failure, got %v %q", w.Code, w.Body.String())
		}
	})

	t.Run("RPCError_Returns500", func(t *testing.T) {
		mockClient.CallRPCFunc = callerPeers(func(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
			return nil, errors.New("rpc error")
		})
		req := asCaller(httptest.NewRequest("GET", "/api/orders/saga/11111111-1111-4111-8111-111111111111", nil))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Errorf("Expected status InternalServerError, got %v", w.Code)
		}
	})
}

func TestOrderHandler_GetSagaStatus_NonUUIDID_Returns400WithoutRPC(t *testing.T) {
	calls := 0
	h := NewOrderHandler(&MockRPCClient{CallRPCFunc: func(context.Context, string, string, any, map[string]any) ([]byte, error) {
		calls++
		return nil, errors.New("must not be called")
	}})
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	for _, id := range []string{"null", "undefined", "saga1"} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, asCaller(httptest.NewRequest("GET", "/api/orders/saga/"+id, nil)))
		if w.Code != http.StatusBadRequest {
			t.Errorf("id %q: status = %d, want 400", id, w.Code)
		}
	}
	if calls != 0 {
		t.Errorf("RPC called %d times, want 0", calls)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("read failure") }

func TestOrderHandler_Checkout_BodyReadError(t *testing.T) {
	h := NewOrderHandler(&MockRPCClient{})
	req := asCaller(httptest.NewRequest("POST", "/api/orders/checkout", errReader{}))
	w := httptest.NewRecorder()
	h.Checkout(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("Expected status BadRequest, got %v", w.Code)
	}
}

func TestOrderHandler_GetSagaStatus_MissingID(t *testing.T) {
	h := NewOrderHandler(&MockRPCClient{})
	req := httptest.NewRequest("GET", "/api/orders/saga/", nil)
	w := httptest.NewRecorder()
	h.GetSagaStatus(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("Expected status BadRequest, got %v", w.Code)
	}
}
