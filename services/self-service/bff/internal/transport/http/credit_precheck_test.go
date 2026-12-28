package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// checkoutStub plays the cart, customer-management and credit-check RPC peers and records what
// the checkout did, so each test states only the answer it cares about.
type checkoutStub struct {
	cart, credit               []byte
	cartErr, credErr, partyErr error

	calls     []string // "exchange/routingKey" of every RPC, in order
	creditReq map[string]any
	creditCtx context.Context
	headers   map[string]any
	published []string
	pubPayld  map[string]any
}

func (s *checkoutStub) handler() *OrderHandler {
	c := &MockRPCClient{
		CallRPCFunc: func(ctx context.Context, ex, key string, payload any, headers map[string]any) ([]byte, error) {
			s.calls = append(s.calls, ex+"/"+key)
			switch key {
			case queryPartySearch:
				return []byte(`[{"id":"party1"}]`), s.partyErr
			case queryCustomerSearch:
				return []byte(`[{"id":"cust1"}]`), nil
			case "query.cart.get":
				return s.cart, s.cartErr
			case "cmd.credit.check.assess":
				s.creditCtx, s.headers = ctx, headers
				raw, _ := json.Marshal(payload)
				_ = json.Unmarshal(raw, &s.creditReq)
				return s.credit, s.credErr
			}
			return nil, fmt.Errorf("unexpected rpc %s", key)
		},
		PublishCommandFunc: func(_ context.Context, _, key string, payload any) error {
			s.published = append(s.published, key)
			s.pubPayld, _ = payload.(map[string]any)
			return nil
		},
	}
	h := NewOrderHandler(c)
	h.EnableCreditPrecheck(true)
	return h
}

func newStub() *checkoutStub {
	return &checkoutStub{
		cart:   []byte(`{"id":"11111111-1111-4111-8111-111111111111","customerId":"cust1","totalPriceAmount":49.9,"totalPriceCurrency":"EUR"}`),
		credit: []byte(`{"customerId":"cust1","decision":"approved","score":580,"reasons":["TENURE_24M"],"ruleSet":"rules-v1"}`),
	}
}

func (s *checkoutStub) post(h *OrderHandler, body string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	req := httptest.NewRequest("POST", "/api/orders/checkout", strings.NewReader(withPaymentMethod(body)))
	req.Header.Set("Authorization", "Bearer t")
	req = asCaller(req)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return w
}

const checkoutBody = `{"cartId":"11111111-1111-4111-8111-111111111111","customerId":"cust1","paymentDetails":{"token":"tok_mock_visa_4242"}}`

func decode(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("body %q: %v", w.Body, err)
	}
	return m
}

func (s *checkoutStub) assertNothingPublished(t *testing.T) {
	t.Helper()
	if len(s.published) != 0 {
		t.Errorf("published %v, want nothing: a checkout without an approval must not reach the saga", s.published)
	}
}

func TestCheckoutCreditPrecheck_ApprovedProceedsWithTheCustomerAndCorrelation(t *testing.T) {
	s := newStub()
	w := s.post(s.handler(), checkoutBody)

	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d (%s)", w.Code, w.Body)
	}
	sagaID := decode(t, w)["sagaId"]
	if len(s.published) != 1 || s.published[0] != cmdOrderCheckoutSubmit {
		t.Fatalf("published = %v", s.published)
	}
	if s.pubPayld["sagaId"] != sagaID {
		t.Errorf("published sagaId %v != response %v", s.pubPayld["sagaId"], sagaID)
	}
	// The credit check is asked after the cart is read and before the saga command. The caller's
	// customer is resolved from the token first (party, then customer); the customer is not read
	// again for credit facts, Credit Check looks the history up itself.
	want := []string{"tmf.party/query.party.search", "tmf.customer/query.customer.search", "ex.domain.commerce/query.cart.get", "ex.domain.sales/cmd.credit.check.assess"}
	if strings.Join(s.calls, ",") != strings.Join(want, ",") {
		t.Errorf("calls = %v, want %v", s.calls, want)
	}
	wantReq := map[string]any{
		"customerId": "cust1", "monthlyAmount": 49.9, "currency": "EUR",
		"cartId": "11111111-1111-4111-8111-111111111111", "orderId": sagaID,
	}
	// Exactly these fields: no credit facts (tenure, defaults, arrears) travel with the request,
	// whatever the customer record carries.
	if len(s.creditReq) != len(wantReq) {
		t.Errorf("credit request = %v, want only %v", s.creditReq, wantReq)
	}
	for k, v := range wantReq {
		if s.creditReq[k] != v {
			t.Errorf("credit request %s = %v, want %v (request %v)", k, s.creditReq[k], v, s.creditReq)
		}
	}
	if s.headers["Authorization"] != "Bearer t" {
		t.Errorf("headers = %v, want the caller's Authorization forwarded", s.headers)
	}
}

func TestCheckoutCreditPrecheck_DeclinedStopsTheCheckout(t *testing.T) {
	s := newStub()
	s.credit = []byte(`{"decision":"declined","score":310,"reasons":["PRIOR_DEFAULTS","ARREARS"],"ruleSet":"rules-v1"}`)
	w := s.post(s.handler(), checkoutBody)

	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d (%s)", w.Code, w.Body)
	}
	body := decode(t, w)
	msg, _ := body["error"].(string)
	for _, want := range []string{"declined", "PRIOR_DEFAULTS", "ARREARS"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error = %q, want it to say %q", msg, want)
		}
	}
	if body["decision"] != "declined" || fmt.Sprint(body["reasons"]) != "[PRIOR_DEFAULTS ARREARS]" || body["correlationId"] == "" {
		t.Errorf("body = %v", body)
	}
	s.assertNothingPublished(t)
}

// A referral is not a refusal: a held order must exist, so the checkout is accepted and the saga
// command carries the referral (the reason codes), which makes POCV hold the order for review.
func TestCheckoutCreditPrecheck_ReferredGoesToTheSagaWithTheReferral(t *testing.T) {
	for name, tc := range map[string]struct{ reply, wantReasons string }{
		"with reasons":    {`{"decision":"referred","score":430,"reasons":["PRIOR_DEFAULTS"],"ruleSet":"rules-v1"}`, `["PRIOR_DEFAULTS"]`},
		"without reasons": {`{"decision":"referred"}`, `[]`},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStub()
			s.credit = []byte(tc.reply)
			w := s.post(s.handler(), checkoutBody)

			if w.Code != http.StatusAccepted {
				t.Fatalf("status = %d (%s), want 202: the order is held, not refused", w.Code, w.Body)
			}
			if body := decode(t, w); body["status"] != "PENDING" || body["sagaId"] != s.pubPayld["sagaId"] {
				t.Errorf("body = %v", body)
			}
			if len(s.published) != 1 || s.published[0] != cmdOrderCheckoutSubmit {
				t.Fatalf("published = %v", s.published)
			}
			raw, _ := json.Marshal(s.pubPayld["creditReferral"])
			if string(raw) != `{"reasons":`+tc.wantReasons+`}` {
				t.Errorf("creditReferral = %s, want the reasons", raw)
			}
		})
	}
}

// Only Credit Check can refer a checkout. The command is built from an allow-list of fields, so a
// referral smuggled in the caller's body in any casing (POCV decodes case-insensitively), nested,
// duplicated or beside other unknown fields never reaches the saga: an approved checkout carries
// exactly cartId, customerId and sagaId.
func TestCheckoutCreditPrecheck_TheCallerCannotSupplyAReferral(t *testing.T) {
	forged := `{"reasons":["FORGED"]}`
	for name, body := range map[string]string{
		"exact key":     `"creditReferral":` + forged,
		"capitalised":   `"CreditReferral":` + forged,
		"upper case":    `"CREDITREFERRAL":` + forged,
		"mixed case":    `"cReDiTrEfErRaL":` + forged,
		"duplicate":     `"creditReferral":` + forged + `,"CreditReferral":` + forged + `,"creditReferral":null`,
		"nested":        `"x":{"creditReferral":` + forged + `},"order":{"CreditReferral":` + forged + `}`,
		"cased id keys": `"CartID":"22222222-2222-4222-8222-222222222222","SagaId":"s","CustomerId":"other","CreditReferral":` + forged,
	} {
		t.Run(name, func(t *testing.T) {
			s := newStub()
			w := s.post(s.handler(), `{"cartId":"11111111-1111-4111-8111-111111111111","customerId":"cust1",`+body+`}`)

			if w.Code != http.StatusAccepted {
				t.Fatalf("status = %d (%s)", w.Code, w.Body)
			}
			if len(s.pubPayld) != 4 {
				t.Errorf("published %v, want only cartId, customerId, sagaId and the checked paymentMethodToken", s.pubPayld)
			}
			raw, _ := json.Marshal(s.pubPayld)
			if strings.Contains(strings.ToLower(string(raw)), "referral") || strings.Contains(string(raw), "FORGED") {
				t.Errorf("published %s, want no referral for an approved checkout", raw)
			}
			if s.pubPayld["cartId"] != "11111111-1111-4111-8111-111111111111" || s.pubPayld["customerId"] != "cust1" || s.pubPayld["sagaId"] != decode(t, w)["sagaId"] {
				t.Errorf("published %v, want the checked cart, the caller's customer and the issued saga id", s.pubPayld)
			}
		})
	}
}

// A referred checkout carries Credit Check's reasons, not the forged ones the caller sent.
func TestCheckoutCreditPrecheck_AReferralIsCreditChecksNotTheCallers(t *testing.T) {
	s := newStub()
	s.credit = []byte(`{"decision":"referred","reasons":["ARREARS"]}`)
	w := s.post(s.handler(), `{"cartId":"11111111-1111-4111-8111-111111111111","customerId":"cust1","CreditReferral":{"reasons":["FORGED"]}}`)

	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d (%s)", w.Code, w.Body)
	}
	if raw, _ := json.Marshal(s.pubPayld["creditReferral"]); string(raw) != `{"reasons":["ARREARS"]}` {
		t.Errorf("creditReferral = %s, want Credit Check's reasons", raw)
	}
	if len(s.pubPayld) != 5 {
		t.Errorf("published %v, want cartId, customerId, sagaId, paymentMethodToken and creditReferral", s.pubPayld)
	}
}

// Fail closed: with no answer there is no approval, so the checkout does not reach the saga.
func TestCheckoutCreditPrecheck_NoAnswerFailsClosed(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		s := newStub()
		s.credErr = context.DeadlineExceeded
		w := s.post(s.handler(), checkoutBody)
		if w.Code != http.StatusGatewayTimeout {
			t.Fatalf("status = %d (%s)", w.Code, w.Body)
		}
		s.assertNothingPublished(t)
	})
	t.Run("the wait is bounded", func(t *testing.T) {
		s := newStub()
		s.post(s.handler(), checkoutBody)
		if s.creditCtx == nil {
			t.Fatal("credit check was not asked")
		}
		dl, ok := s.creditCtx.Deadline()
		if !ok || time.Until(dl) > 11*time.Second {
			t.Errorf("credit RPC deadline = %v (set %v), want one of at most 10s", dl, ok)
		}
	})
	t.Run("transport error", func(t *testing.T) {
		s := newStub()
		s.credErr = errors.New("broker down")
		w := s.post(s.handler(), checkoutBody)
		if w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), "broker down") {
			t.Fatalf("status = %d body = %s", w.Code, w.Body)
		}
		s.assertNothingPublished(t)
	})
	for name, reply := range map[string]string{
		"error envelope":   `{"error":"customerId is required","code":"invalid_request"}`,
		"unknown decision": `{"decision":"maybe","reasons":[]}`,
		"not json":         `oops`,
		"no decision":      `{}`,
	} {
		t.Run(name, func(t *testing.T) {
			s := newStub()
			s.credit = []byte(reply)
			w := s.post(s.handler(), checkoutBody)
			if w.Code != http.StatusBadGateway {
				t.Fatalf("status = %d (%s)", w.Code, w.Body)
			}
			s.assertNothingPublished(t)
		})
	}
}

func TestCheckoutCreditPrecheck_FactLookupFailuresStopTheCheckout(t *testing.T) {
	t.Run("cart rpc error", func(t *testing.T) {
		s := newStub()
		s.cartErr = errors.New("boom")
		if w := s.post(s.handler(), checkoutBody); w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d", w.Code)
		}
		s.assertNothingPublished(t)
	})
	t.Run("cart not found is passed through", func(t *testing.T) {
		s := newStub()
		s.cart = []byte(`{"error":"cart not found","code":"NOT_FOUND"}`)
		if w := s.post(s.handler(), checkoutBody); w.Code != http.StatusNotFound {
			t.Fatalf("status = %d", w.Code)
		}
		s.assertNothingPublished(t)
	})
	t.Run("unreadable cart", func(t *testing.T) {
		s := newStub()
		s.cart = []byte(`nope`)
		if w := s.post(s.handler(), checkoutBody); w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d", w.Code)
		}
		s.assertNothingPublished(t)
	})
}

// Credit Check holds the thresholds per currency (docs: credit-check ARCHITECTURE s.2): the BFF
// sends the cart's own currency and lets Credit Check decide. It neither converts nor refuses
// locally, and a currency Credit Check has no thresholds for is a readable 422.
func TestCheckoutCreditPrecheck_CurrencyHandling(t *testing.T) {
	t.Run("a non-EUR cart is scored in its own currency", func(t *testing.T) {
		s := newStub()
		s.cart = []byte(`{"id":"11111111-1111-4111-8111-111111111111","customerId":"cust1","totalPriceAmount":49.9,"totalPriceCurrency":"GBP"}`)
		w := s.post(s.handler(), checkoutBody)
		if w.Code != http.StatusAccepted || s.creditReq["currency"] != "GBP" || s.creditReq["monthlyAmount"] != 49.9 {
			t.Fatalf("status = %d body = %s request = %v", w.Code, w.Body, s.creditReq)
		}
	})
	t.Run("a currency Credit Check has no thresholds for is refused with its own code", func(t *testing.T) {
		s := newStub()
		s.cart = []byte(`{"customerId":"cust1","totalPriceAmount":49.9,"totalPriceCurrency":"USD"}`)
		s.credit = []byte(`{"error":"unsupported currency: USD","code":"unsupported_currency"}`)
		w := s.post(s.handler(), checkoutBody)
		body := decode(t, w)
		if w.Code != http.StatusUnprocessableEntity || body["code"] != "CREDIT_CURRENCY_UNSUPPORTED" || !strings.Contains(body["error"].(string), "USD") || body["correlationId"] == "" {
			t.Fatalf("status = %d body = %s", w.Code, w.Body)
		}
		if s.creditReq["currency"] != "USD" {
			t.Errorf("request = %v, Credit Check must be asked in the cart's currency", s.creditReq)
		}
		s.assertNothingPublished(t)
	})
	t.Run("a cart without a total is scored as a zero EUR amount", func(t *testing.T) {
		s := newStub()
		s.cart = []byte(`{"id":"11111111-1111-4111-8111-111111111111","customerId":"cust1"}`)
		w := s.post(s.handler(), checkoutBody)
		if w.Code != http.StatusAccepted || s.creditReq["monthlyAmount"] != 0.0 || s.creditReq["currency"] != "EUR" {
			t.Fatalf("status = %d request = %v", w.Code, s.creditReq)
		}
	})
	t.Run("a blank-padded currency (CHAR(3) of an unpriced cart) is no currency", func(t *testing.T) {
		s := newStub()
		s.cart = []byte(`{"id":"11111111-1111-4111-8111-111111111111","customerId":"cust1","totalPriceAmount":0,"totalPriceCurrency":"   "}`)
		w := s.post(s.handler(), checkoutBody)
		if w.Code != http.StatusAccepted || s.creditReq["currency"] != "EUR" {
			t.Fatalf("status = %d body = %s request = %v", w.Code, w.Body, s.creditReq)
		}
	})
}

// The checkout no longer reads the customer for credit facts: whatever the customer record
// carries (the old creditDefaultsLast24Months / creditArrearsAmount characteristics included),
// and even when customer-management is unreachable, the request is the same and the decision is
// Credit Check's.
func TestCheckoutCreditPrecheck_DoesNotReadTheCustomerForFacts(t *testing.T) {
	s := newStub() // the stub has no customer.get peer: reading the customer fails the checkout
	w := s.post(s.handler(), checkoutBody)
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d (%s)", w.Code, w.Body)
	}
	for _, c := range s.calls {
		if c == "tmf.customer/query.customer.get" {
			t.Errorf("calls = %v, the customer must not be read for credit facts", s.calls)
		}
	}
	for _, k := range []string{"tenureMonths", "defaultsLast24Months", "arrearsAmount"} {
		if _, present := s.creditReq[k]; present {
			t.Errorf("credit request carries %s: %v", k, s.creditReq)
		}
	}
}

// A refusal without reason codes still reads as a sentence and carries an empty list, not null.
func TestCheckoutCreditPrecheck_RefusalWithoutReasons(t *testing.T) {
	s := newStub()
	s.credit = []byte(`{"decision":"declined"}`)
	w := s.post(s.handler(), checkoutBody)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d", w.Code)
	}
	if body := decode(t, w); body["error"] != "Credit check declined." || fmt.Sprint(body["reasons"]) != "[]" {
		t.Errorf("body = %v", body)
	}
}

// With the pre-check off (CREDIT_PRECHECK_ENABLED=false; the handler's zero value, main.go sets it from config) the checkout makes no
// customer or credit RPC; it still reads the cart to be sure the order has an owner.
func TestCheckoutCreditPrecheck_OffReadsOnlyTheCart(t *testing.T) {
	var rpcs []string
	c := &MockRPCClient{
		CallRPCFunc: callerPeers(func(_ context.Context, _, key string, _ any, _ map[string]any) ([]byte, error) {
			rpcs = append(rpcs, key)
			if key == queryCartGet {
				return newStub().cart, nil
			}
			return nil, fmt.Errorf("credit-check is not deployed")
		}),
		PublishCommandFunc: func(_ context.Context, _, key string, _ any) error {
			rpcs = append(rpcs, "publish:"+key)
			return nil
		},
	}
	w := newStub().post(NewOrderHandler(c), checkoutBody) // not enabled: off
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d (%s), want 202", w.Code, w.Body.String())
	}
	if len(rpcs) != 2 || rpcs[0] != queryCartGet || rpcs[1] != "publish:"+cmdOrderCheckoutSubmit {
		t.Errorf("calls = %v, want the cart read then the checkout publish (the caller lookups are not recorded)", rpcs)
	}
}

// The order is created from the cart, so a cart with no customer (an anonymous one) or another
// customer's is refused with 422 whether or not the pre-check is on, and nothing is published.
func TestCheckout_CartWithoutTheCheckingOutCustomerIsRefused(t *testing.T) {
	cases := []struct{ name, cart, code string }{
		{"anonymous cart", `{"id":"11111111-1111-4111-8111-111111111111","customerId":""}`, codeCartHasNoCustomer},
		{"cart without the field", `{"id":"11111111-1111-4111-8111-111111111111"}`, codeCartHasNoCustomer},
		{"another customer's cart", `{"id":"11111111-1111-4111-8111-111111111111","customerId":"cust2"}`, codeCartOtherCustomer},
	}
	for _, precheck := range []bool{true, false} {
		for _, tc := range cases {
			s := newStub()
			s.cart = []byte(tc.cart)
			h := s.handler()
			h.EnableCreditPrecheck(precheck)
			w := s.post(h, checkoutBody)
			if w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("%s (precheck %v): status = %d (%s), want 422", tc.name, precheck, w.Code, w.Body)
			}
			body := decode(t, w)
			if body["code"] != tc.code || body["error"] == "" || body["correlationId"] == "" {
				t.Errorf("%s: body = %v, want code %s with error and correlationId", tc.name, body, tc.code)
			}
			s.assertNothingPublished(t)
			for _, call := range s.calls {
				if strings.Contains(call, "credit") {
					t.Errorf("%s: credit was asked for a cart that cannot be ordered", tc.name)
				}
			}
		}
	}
}

func TestHandler_EnableCreditPrecheckReachesTheCheckout(t *testing.T) {
	var asked bool
	c := &MockRPCClient{
		CallRPCFunc: callerPeers(func(_ context.Context, _, key string, _ any, _ map[string]any) ([]byte, error) {
			if key == queryCartGet {
				return newStub().cart, nil
			}
			asked = true
			return nil, errors.New("no peer")
		}),
		PublishCommandFunc: func(context.Context, string, string, any) error { return nil },
	}
	post := func(h *Handler) int {
		mux := http.NewServeMux()
		h.RegisterRoutes(mux)
		return serveAsCaller(mux, "POST", "/api/orders/checkout", checkoutBody).Code
	}
	h := NewHandler(c, nil)
	if code := post(h); code != http.StatusAccepted || asked {
		t.Fatalf("default: status %d, asked credit %v; want 202 and no RPC", code, asked)
	}
	h.EnableCreditPrecheck(true)
	if code := post(h); code == http.StatusAccepted || !asked {
		t.Fatalf("enabled: status %d, asked %v; want a refusal after an RPC", code, asked)
	}
}
