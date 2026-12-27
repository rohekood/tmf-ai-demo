package http

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// callerRig is an OrderHandler whose RPC peers are scripted per routing key, recording every call
// and every command published, so each test states only the peer answers it cares about.
type callerRig struct {
	replies   map[string][]byte
	errs      map[string]error
	calls     []string
	published []map[string]any
	mux       *http.ServeMux
}

func newCallerRig() *callerRig {
	r := &callerRig{
		replies: map[string][]byte{
			queryPartySearch:    []byte(`[{"id":"party1"}]`),
			queryCustomerSearch: []byte(`[{"id":"` + testCustomer + `"}]`),
			queryCartGet:        []byte(`{"id":"` + testCartID + `","customerId":"` + testCustomer + `"}`),
		},
		errs: map[string]error{},
	}
	c := &MockRPCClient{
		CallRPCFunc: func(_ context.Context, _, key string, _ any, _ map[string]any) ([]byte, error) {
			r.calls = append(r.calls, key)
			return r.replies[key], r.errs[key]
		},
		PublishCommandFunc: func(_ context.Context, _, key string, payload any) error {
			r.calls = append(r.calls, "publish:"+key)
			m, _ := payload.(map[string]any)
			r.published = append(r.published, m)
			return nil
		},
	}
	r.mux = http.NewServeMux()
	NewOrderHandler(c).RegisterRoutes(r.mux)
	return r
}

// post sends body; a checkout body gets a payment method token unless it names one
// (withPaymentMethod), so tests about something else need not repeat it. postRaw sends it as given.
func (r *callerRig) post(path, body string, verified bool) *httptest.ResponseRecorder {
	if path == checkoutPath {
		body = withPaymentMethod(body)
	}
	return r.postRaw(path, body, verified)
}

func (r *callerRig) postRaw(path, body string, verified bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	if verified {
		req = asCaller(req)
	}
	w := httptest.NewRecorder()
	r.mux.ServeHTTP(w, req)
	return w
}

func (r *callerRig) called(key string) bool {
	for _, c := range r.calls {
		if c == key || c == "publish:"+key {
			return true
		}
	}
	return false
}

const (
	checkoutPath = "/api/orders/checkout"
	cartAddPath  = "/api/cart/items"
)

func cartBody(extra string) string {
	return `{"cartId":"` + testCartID + `"` + extra + `}`
}

// The caller's customer comes from the verified token. A customerId in the body is optional, and
// one that names anybody else is refused before the cart is even read.
func TestCheckout_CustomerComesFromTheToken(t *testing.T) {
	t.Run("a body naming another customer is refused 403 and nothing is read or published", func(t *testing.T) {
		r := newCallerRig()
		// The cart really is cust2's: naming its owner must not let the caller check it out.
		r.replies[queryCartGet] = []byte(`{"id":"` + testCartID + `","customerId":"cust2"}`)
		w := r.post(checkoutPath, cartBody(`,"customerId":"cust2"`), true)
		if w.Code != http.StatusForbidden || decode(t, w)["code"] != codeCustomerMismatch {
			t.Fatalf("got %d %s, want 403 %s", w.Code, w.Body, codeCustomerMismatch)
		}
		if r.called(queryCartGet) || len(r.published) != 0 {
			t.Errorf("calls = %v, want no cart read and nothing published", r.calls)
		}
	})
	t.Run("another customer's cart is refused 422 even without a body customer", func(t *testing.T) {
		r := newCallerRig()
		r.replies[queryCartGet] = []byte(`{"id":"` + testCartID + `","customerId":"cust2"}`)
		w := r.post(checkoutPath, cartBody(""), true)
		if w.Code != http.StatusUnprocessableEntity || decode(t, w)["code"] != codeCartOtherCustomer {
			t.Fatalf("got %d %s, want 422 %s", w.Code, w.Body, codeCartOtherCustomer)
		}
		if len(r.published) != 0 {
			t.Error("the checkout reached the saga")
		}
	})
	t.Run("an absent, null, empty or own body customer is accepted and the token's customer is published", func(t *testing.T) {
		for _, extra := range []string{``, `,"customerId":null`, `,"customerId":""`, `,"customerId":"` + testCustomer + `"`} {
			r := newCallerRig()
			if w := r.post(checkoutPath, cartBody(extra), true); w.Code != http.StatusAccepted {
				t.Fatalf("body %q: got %d %s, want 202", extra, w.Code, w.Body)
			}
			if len(r.published) != 1 || r.published[0]["customerId"] != testCustomer {
				t.Errorf("body %q: published %v, want customerId %s from the token", extra, r.published, testCustomer)
			}
		}
	})
	t.Run("a body customer of the wrong type is refused 403", func(t *testing.T) {
		r := newCallerRig()
		if w := r.post(checkoutPath, cartBody(`,"customerId":7`), true); w.Code != http.StatusForbidden {
			t.Fatalf("got %d, want 403", w.Code)
		}
	})
	t.Run("no verified email is 401 and no RPC is made", func(t *testing.T) {
		r := newCallerRig()
		if w := r.post(checkoutPath, cartBody(""), false); w.Code != http.StatusUnauthorized || len(r.calls) != 0 {
			t.Fatalf("got %d, calls %v; want 401 and no calls", w.Code, r.calls)
		}
	})
	t.Run("a caller without a customer is refused 403", func(t *testing.T) {
		for name, set := range map[string]func(*callerRig){
			"no party":    func(r *callerRig) { r.replies[queryPartySearch] = []byte(`[]`) },
			"no customer": func(r *callerRig) { r.replies[queryCustomerSearch] = []byte(`[]`) },
		} {
			r := newCallerRig()
			set(r)
			w := r.post(checkoutPath, cartBody(""), true)
			if w.Code != http.StatusForbidden || decode(t, w)["code"] != codeNoCustomer {
				t.Errorf("%s: got %d %s, want 403 %s", name, w.Code, w.Body, codeNoCustomer)
			}
			if r.called(queryCartGet) || len(r.published) != 0 {
				t.Errorf("%s: calls = %v", name, r.calls)
			}
		}
	})
	t.Run("an ambiguous or failing lookup fails closed", func(t *testing.T) {
		for name, tc := range map[string]struct {
			set  func(*callerRig)
			want int
		}{
			"two parties":   {func(r *callerRig) { r.replies[queryPartySearch] = []byte(`[{"id":"a"},{"id":"b"}]`) }, http.StatusConflict},
			"two customers": {func(r *callerRig) { r.replies[queryCustomerSearch] = []byte(`[{"id":"a"},{"id":"b"}]`) }, http.StatusConflict},
			"party rpc":     {func(r *callerRig) { r.errs[queryPartySearch] = errors.New("boom") }, http.StatusInternalServerError},
			"customer rpc":  {func(r *callerRig) { r.errs[queryCustomerSearch] = context.DeadlineExceeded }, http.StatusGatewayTimeout},
			"customer id":   {func(r *callerRig) { r.replies[queryCustomerSearch] = []byte(`[{"name":"x"}]`) }, http.StatusInternalServerError},
		} {
			r := newCallerRig()
			tc.set(r)
			if w := r.post(checkoutPath, cartBody(""), true); w.Code != tc.want || len(r.published) != 0 {
				t.Errorf("%s: got %d, want %d with nothing published", name, w.Code, tc.want)
			}
		}
	})
}

func TestCheckout_NonUUIDCartIsRefusedUpFront(t *testing.T) {
	for _, id := range []string{"cart1", "c1", "../x", "1234"} {
		r := newCallerRig()
		w := r.post(checkoutPath, `{"cartId":"`+id+`"}`, true)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "cartId must be a UUID") {
			t.Errorf("cartId %q: got %d %s, want 400", id, w.Code, w.Body)
		}
		if len(r.calls) != 0 {
			t.Errorf("cartId %q: calls = %v, want none before the 400", id, r.calls)
		}
	}
}

func TestCartAdd_CustomerComesFromTheToken(t *testing.T) {
	t.Run("the command carries the token's customer whatever the body omits", func(t *testing.T) {
		r := newCallerRig()
		r.replies[queryCartGet] = []byte(`{"error":"cart not found","code":"NOT_FOUND"}`)
		if w := r.post(cartAddPath, cartBody(`,"offeringId":"o1"`), true); w.Code != http.StatusOK {
			t.Fatalf("got %d %s", w.Code, w.Body)
		}
		if len(r.published) != 1 || r.published[0]["customerId"] != testCustomer {
			t.Errorf("published %v, want customerId %s", r.published, testCustomer)
		}
	})
	t.Run("a body naming another customer is refused 403 and nothing is published", func(t *testing.T) {
		r := newCallerRig()
		w := r.post(cartAddPath, cartBody(`,"customerId":"cust2"`), true)
		if w.Code != http.StatusForbidden || decode(t, w)["code"] != codeCustomerMismatch || len(r.published) != 0 {
			t.Fatalf("got %d %s, published %v", w.Code, w.Body, r.published)
		}
	})
	t.Run("a new cart (no cartId) needs no cart read", func(t *testing.T) {
		r := newCallerRig()
		if w := r.post(cartAddPath, `{"offeringId":"o1"}`, true); w.Code != http.StatusOK {
			t.Fatalf("got %d %s", w.Code, w.Body)
		}
		if r.called(queryCartGet) {
			t.Error("the cart was read for a cart id the BFF just generated")
		}
	})
	t.Run("no verified email is 401", func(t *testing.T) {
		r := newCallerRig()
		if w := r.post(cartAddPath, cartBody(""), false); w.Code != http.StatusUnauthorized || len(r.published) != 0 {
			t.Fatalf("got %d", w.Code)
		}
	})
	t.Run("a caller without a customer is refused 403", func(t *testing.T) {
		r := newCallerRig()
		r.replies[queryCustomerSearch] = []byte(`[]`)
		if w := r.post(cartAddPath, cartBody(""), true); w.Code != http.StatusForbidden || len(r.published) != 0 {
			t.Fatalf("got %d", w.Code)
		}
	})
	t.Run("a non-UUID cartId is 400 before any RPC", func(t *testing.T) {
		r := newCallerRig()
		if w := r.post(cartAddPath, `{"cartId":"cart1"}`, true); w.Code != http.StatusBadRequest || len(r.calls) != 0 {
			t.Fatalf("got %d, calls %v", w.Code, r.calls)
		}
	})
}

// Items go only into a cart that is new, anonymous or the caller's: the cart service keeps the
// latest customer, so adding to somebody else's cart would take it over.
func TestCartAdd_ExistingCartMustNotBelongToAnotherCustomer(t *testing.T) {
	cases := []struct {
		name  string
		reply string
		err   error
		want  int
	}{
		{"own cart", `{"customerId":"cust1"}`, nil, http.StatusOK},
		{"anonymous cart", `{"customerId":""}`, nil, http.StatusOK},
		{"unknown cart", `{"error":"cart not found","code":"NOT_FOUND"}`, nil, http.StatusOK},
		{"another customer's cart", `{"customerId":"cust2"}`, nil, http.StatusUnprocessableEntity},
		{"cart service error reply", `{"error":"db down","code":"INTERNAL"}`, nil, http.StatusBadGateway},
		{"cart rpc failure", ``, errors.New("boom"), http.StatusInternalServerError},
		{"unreadable cart", `not json`, nil, http.StatusInternalServerError},
	}
	for _, tc := range cases {
		r := newCallerRig()
		r.replies[queryCartGet], r.errs[queryCartGet] = []byte(tc.reply), tc.err
		w := r.post(cartAddPath, cartBody(`,"offeringId":"o1"`), true)
		if w.Code != tc.want {
			t.Errorf("%s: got %d %s, want %d", tc.name, w.Code, w.Body, tc.want)
		}
		if published := len(r.published) == 1; published != (tc.want == http.StatusOK) {
			t.Errorf("%s: published = %v", tc.name, r.published)
		}
	}
	r := newCallerRig()
	r.replies[queryCartGet] = []byte(`{"customerId":"cust2"}`)
	if body := decode(t, r.post(cartAddPath, cartBody(""), true)); body["code"] != codeCartOtherCustomer {
		t.Errorf("code = %v, want %s", body["code"], codeCartOtherCustomer)
	}
}

func TestCartRoutes_NonUUIDIdsAreRefused(t *testing.T) {
	r := newCallerRig()
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/cart/cart1"},
		{"DELETE", "/api/cart/cart1/items/" + testItemID},
		{"DELETE", "/api/cart/" + testCartID + "/items/item1"},
	} {
		w := httptest.NewRecorder()
		r.mux.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s %s: got %d, want 400", tc.method, tc.path, w.Code)
		}
	}
	if len(r.calls) != 0 {
		t.Errorf("calls = %v, want none", r.calls)
	}
}

func (r *callerRig) do(method, path string, verified bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if verified {
		req = asCaller(req)
	}
	w := httptest.NewRecorder()
	r.mux.ServeHTTP(w, req)
	return w
}

// Reading a cart and removing its items are the owner's: the cart's UUID is not a capability.
func TestCartReadAndRemove_AreTheOwners(t *testing.T) {
	cartPath := "/api/cart/" + testCartID
	itemPath := cartPath + "/items/" + testItemID
	routes := []struct{ name, method, path, command string }{
		{"get", "GET", cartPath, ""},
		{"remove", "DELETE", itemPath, cmdCartItemRemove},
	}
	other := []byte(`{"id":"` + testCartID + `","customerId":"cust2"}`)
	for _, rt := range routes {
		t.Run(rt.name+": another customer's cart is 422 and not revealed or changed", func(t *testing.T) {
			r := newCallerRig()
			r.replies[queryCartGet] = other
			w := r.do(rt.method, rt.path, true)
			if w.Code != http.StatusUnprocessableEntity || decode(t, w)["code"] != codeCartOtherCustomer {
				t.Fatalf("got %d %s, want 422 %s", w.Code, w.Body, codeCartOtherCustomer)
			}
			if strings.Contains(w.Body.String(), "cust2") || (rt.command != "" && r.called(rt.command)) {
				t.Errorf("body %s calls %v: leaked or changed the cart", w.Body, r.calls)
			}
		})
		t.Run(rt.name+": a caller without a customer cannot touch an owned cart", func(t *testing.T) {
			r := newCallerRig()
			r.replies[queryCustomerSearch] = []byte(`[]`)
			if w := r.do(rt.method, rt.path, true); w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("got %d, want 422", w.Code)
			}
		})
		t.Run(rt.name+": no verified email is 401", func(t *testing.T) {
			r := newCallerRig()
			if w := r.do(rt.method, rt.path, false); w.Code != http.StatusUnauthorized || len(r.calls) != 0 {
				t.Fatalf("got %d calls %v, want 401 and no RPC", w.Code, r.calls)
			}
		})
		t.Run(rt.name+": an identity lookup failure is answered", func(t *testing.T) {
			r := newCallerRig()
			r.errs[queryPartySearch] = errors.New("boom")
			if w := r.do(rt.method, rt.path, true); w.Code == http.StatusOK || w.Code == http.StatusNoContent {
				t.Fatalf("got %d, want a failure", w.Code)
			}
		})
	}
	t.Run("get: the owner and an anonymous cart are served", func(t *testing.T) {
		for _, cart := range []string{`{"id":"x","customerId":"` + testCustomer + `"}`, `{"id":"x"}`} {
			r := newCallerRig()
			r.replies[queryCartGet] = []byte(cart)
			if w := r.do("GET", cartPath, true); w.Code != http.StatusOK || w.Body.String() != cart {
				t.Fatalf("cart %s: got %d %s", cart, w.Code, w.Body)
			}
		}
	})
	t.Run("get: an unparseable cart reply is a failure", func(t *testing.T) {
		r := newCallerRig()
		r.replies[queryCartGet] = []byte(`not json`)
		if w := r.do("GET", cartPath, true); w.Code == http.StatusOK {
			t.Fatalf("got %d, want a failure", w.Code)
		}
	})
	t.Run("remove: the owner's item is removed", func(t *testing.T) {
		r := newCallerRig()
		r.replies[cmdCartItemRemove] = []byte(`{"status":"removed"}`)
		if w := r.do("DELETE", itemPath, true); w.Code != http.StatusNoContent || !r.called(cmdCartItemRemove) {
			t.Fatalf("got %d calls %v, want 204 and a remove", w.Code, r.calls)
		}
	})
}
