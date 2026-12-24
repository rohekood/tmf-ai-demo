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
	cart, customer, credit              []byte
	cartErr, custErr, credErr, partyErr error

	calls     []string // "exchange/routingKey" of every RPC, in order
	creditReq map[string]any
	creditCtx context.Context
	headers   map[string]any
	published []string
	pubPayld  map[string]any
}

const stubNow = "2026-12-24T12:00:00Z"

func (s *checkoutStub) handler() *OrderHandler {
	now, _ := time.Parse(time.RFC3339, stubNow)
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
			case "query.customer.get":
				return s.customer, s.custErr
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
	h.now = func() time.Time { return now }
	return h
}

func newStub() *checkoutStub {
	return &checkoutStub{
		cart:     []byte(`{"id":"11111111-1111-4111-8111-111111111111","customerId":"cust1","totalPriceAmount":49.9,"totalPriceCurrency":"EUR"}`),
		customer: []byte(`{"id":"cust1","validForStart":"2024-06-24T12:00:00Z","createdAt":"2025-01-01T00:00:00Z","characteristics":[{"name":"creditDefaultsLast24Months","value":"1"},{"name":"creditArrearsAmount","value":"20.5"},{"name":"other","value":"x"}]}`),
		credit:   []byte(`{"customerId":"cust1","decision":"approved","score":580,"reasons":["TENURE_24M"],"ruleSet":"rules-v1"}`),
	}
}

func (s *checkoutStub) post(h *OrderHandler, body string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	req := httptest.NewRequest("POST", "/api/orders/checkout", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer t")
	req = asCaller(req)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return w
}

const checkoutBody = `{"cartId":"11111111-1111-4111-8111-111111111111","customerId":"cust1"}`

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

func TestCheckoutCreditPrecheck_ApprovedProceedsWithTheFactsAndCorrelation(t *testing.T) {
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
	// The credit check is asked after the facts are read and before the saga command.
	// The caller's customer is resolved from the token first (party, then customer).
	want := []string{"tmf.party/query.party.search", "tmf.customer/query.customer.search", "ex.domain.commerce/query.cart.get", "tmf.customer/query.customer.get", "ex.domain.sales/cmd.credit.check.assess"}
	if strings.Join(s.calls, ",") != strings.Join(want, ",") {
		t.Errorf("calls = %v, want %v", s.calls, want)
	}
	wantReq := map[string]any{
		"customerId": "cust1", "monthlyAmount": 49.9, "currency": "EUR",
		"tenureMonths": 30.0, "defaultsLast24Months": 1.0, "arrearsAmount": 20.5,
		"cartId": "11111111-1111-4111-8111-111111111111", "orderId": sagaID,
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

func TestCheckoutCreditPrecheck_DeclinedAndReferredStopTheCheckout(t *testing.T) {
	cases := []struct {
		name, reply, wantText string
		wantReasons           []any
	}{
		{"declined", `{"decision":"declined","score":310,"reasons":["PRIOR_DEFAULTS","ARREARS"],"ruleSet":"rules-v1"}`,
			"declined", []any{"PRIOR_DEFAULTS", "ARREARS"}},
		{"referred", `{"decision":"referred","score":430,"reasons":["PRIOR_DEFAULTS"],"ruleSet":"rules-v1"}`,
			"under review", []any{"PRIOR_DEFAULTS"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newStub()
			s.credit = []byte(tc.reply)
			w := s.post(s.handler(), checkoutBody)

			if w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d (%s)", w.Code, w.Body)
			}
			body := decode(t, w)
			msg, _ := body["error"].(string)
			if !strings.Contains(msg, tc.wantText) {
				t.Errorf("error = %q, want it to say %q", msg, tc.wantText)
			}
			for _, r := range tc.wantReasons {
				if !strings.Contains(msg, r.(string)) {
					t.Errorf("error = %q, want reason %v in it", msg, r)
				}
			}
			if body["decision"] != tc.name || fmt.Sprint(body["reasons"]) != fmt.Sprint(tc.wantReasons) || body["correlationId"] == "" {
				t.Errorf("body = %v", body)
			}
			s.assertNothingPublished(t)
		})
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
	t.Run("customer rpc error", func(t *testing.T) {
		s := newStub()
		s.custErr = context.DeadlineExceeded
		if w := s.post(s.handler(), checkoutBody); w.Code != http.StatusGatewayTimeout {
			t.Fatalf("status = %d", w.Code)
		}
		s.assertNothingPublished(t)
	})
	t.Run("customer not found is passed through", func(t *testing.T) {
		s := newStub()
		s.customer = []byte(`{"error":"customer not found","code":"NOT_FOUND"}`)
		if w := s.post(s.handler(), checkoutBody); w.Code != http.StatusNotFound {
			t.Fatalf("status = %d", w.Code)
		}
		s.assertNothingPublished(t)
	})
	t.Run("unreadable customer", func(t *testing.T) {
		s := newStub()
		s.customer = []byte(`nope`)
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

// The credit facts customer-management lacks (defaults, arrears) are optional characteristics;
// absent means a clean record. A value that cannot be read is not a clean record.
func TestCheckoutCreditPrecheck_CreditFactsFromTheCustomer(t *testing.T) {
	t.Run("no characteristics and no start date: a new, clean customer", func(t *testing.T) {
		s := newStub()
		s.customer = []byte(`{"id":"cust1"}`)
		w := s.post(s.handler(), checkoutBody)
		if w.Code != http.StatusAccepted {
			t.Fatalf("status = %d", w.Code)
		}
		for _, k := range []string{"tenureMonths", "defaultsLast24Months", "arrearsAmount"} {
			if s.creditReq[k] != 0.0 {
				t.Errorf("%s = %v, want 0", k, s.creditReq[k])
			}
		}
	})
	t.Run("createdAt stands in for a missing validForStart", func(t *testing.T) {
		s := newStub()
		s.customer = []byte(`{"validForStart":"0001-01-01T00:00:00Z","createdAt":"2025-12-24T12:00:00Z"}`)
		s.post(s.handler(), checkoutBody)
		if s.creditReq["tenureMonths"] != 12.0 {
			t.Errorf("tenureMonths = %v, want 12", s.creditReq["tenureMonths"])
		}
	})
	for name, ch := range map[string]string{
		"defaults not a number": `{"name":"creditDefaultsLast24Months","value":"many"}`,
		"arrears not a number":  `{"name":"creditArrearsAmount","value":"lots"}`,
	} {
		t.Run(name, func(t *testing.T) {
			s := newStub()
			s.customer = []byte(`{"characteristics":[` + ch + `]}`)
			w := s.post(s.handler(), checkoutBody)
			if w.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d (%s)", w.Code, w.Body)
			}
			s.assertNothingPublished(t)
		})
	}
}

func TestTenureMonths(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		start time.Time
		want  int
	}{
		{time.Time{}, 0},
		{now.AddDate(0, 0, 1), 0},
		{now, 0},
		{now.AddDate(0, -1, 1), 0},
		{now.AddDate(0, -1, 0), 1},
		{now.AddDate(-2, 0, 0), 24},
		{now.AddDate(-2, 0, 1), 23},
	}
	for _, tc := range cases {
		if got := tenureMonths(tc.start, now); got != tc.want {
			t.Errorf("tenureMonths(%v) = %d, want %d", tc.start, got, tc.want)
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

// With the pre-check off (the default; CREDIT_PRECHECK_ENABLED unset) the checkout makes no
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
	w := newStub().post(NewOrderHandler(c), checkoutBody) // the default: off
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
		return serveAsCaller(mux, "POST", "/api/orders/checkout", `{"cartId":"11111111-1111-4111-8111-111111111111","customerId":"cust1"}`).Code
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
