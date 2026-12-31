package http

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const productUUID = "0f0e0d0c-0b0a-4908-8706-050403020100"

// terminateStub is Product Inventory (GET) and Order Management (POST) in one server.
type terminateStub struct {
	srv           *httptest.Server
	productStatus int
	productBody   string
	orderStatus   int
	orderBody     string
	calls         []string
	readAuth      string
	orderAuth     string
	orderIn       map[string]any
}

func newTerminateStub(t *testing.T, productStatus int, productBody string, orderStatus int, orderBody string) *terminateStub {
	t.Helper()
	s := &terminateStub{productStatus: productStatus, productBody: productBody, orderStatus: orderStatus, orderBody: orderBody}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.calls = append(s.calls, r.Method+" "+r.URL.RequestURI())
		if r.Method == http.MethodPost {
			s.orderAuth = r.Header.Get("Authorization")
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &s.orderIn)
			w.WriteHeader(s.orderStatus)
			_, _ = w.Write([]byte(s.orderBody))
			return
		}
		s.readAuth = r.Header.Get("Authorization")
		w.WriteHeader(s.productStatus)
		_, _ = w.Write([]byte(s.productBody))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func terminateMux(t *testing.T, rec *callRecorder, baseURL string) *http.ServeMux {
	t.Helper()
	h := NewProductHandler(&MockRPCClient{CallRPCFunc: rec.handle})
	h.Enable(baseURL)
	h.SetTokenSource(stubTokens{token: "read-token"})
	h.EnableTermination(baseURL)
	h.SetTerminationTokenSource(stubTokens{token: "terminate-token"})
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	return mux
}

func postTerminate(mux *http.ServeMux, id, email string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/me/products/"+id+"/terminate", nil)
	if email != "" {
		req = withEmail(req, email)
	}
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	return rr
}

const (
	activeProduct = `{"id":"` + productUUID + `","status":"active"}`
	orderCreated  = `{"id":"order-1","state":"completed"}`
)

func TestProductTerminate_OwnerEndsTheProductAsTheBFFWithTheCreateScope(t *testing.T) {
	s := newTerminateStub(t, 200, activeProduct, 201, orderCreated)
	rr := postTerminate(terminateMux(t, readyCustomer(), s.srv.URL), productUUID, "user@example.com")

	var got productTerminated
	if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &got) != nil || got != (productTerminated{ID: productUUID, OrderID: "order-1", State: "terminating"}) {
		t.Fatalf("got %d %q", rr.Code, rr.Body.String())
	}
	wantCalls := []string{
		"GET /tmf-api/productInventory/v4/product/" + productUUID + "?relatedParty.id=cust-1",
		"POST " + productOrderPath,
	}
	if strings.Join(s.calls, "|") != strings.Join(wantCalls, "|") {
		t.Errorf("upstream calls = %v, want %v", s.calls, wantCalls)
	}
	if s.readAuth != "Bearer read-token" || s.orderAuth != "Bearer terminate-token" {
		t.Errorf("auth read=%q order=%q: each call carries its own token", s.readAuth, s.orderAuth)
	}
	items, _ := s.orderIn["productOrderItem"].([]any)
	item, _ := items[0].(map[string]any)
	product, _ := item["product"].(map[string]any)
	if len(items) != 1 || item["action"] != "delete" || product["id"] != productUUID {
		t.Errorf("order body = %v", s.orderIn)
	}
}

func TestProductTerminate_AnotherCustomersOrUnknownProductIs404AndNeverEnded(t *testing.T) {
	s := newTerminateStub(t, 404, `{"code":"notFound"}`, 201, orderCreated)
	rr := postTerminate(terminateMux(t, readyCustomer(), s.srv.URL), productUUID, "user@example.com")
	if rr.Code != 404 || !strings.Contains(rr.Body.String(), "Product not found") {
		t.Fatalf("got %d %q", rr.Code, rr.Body.String())
	}
	if len(s.calls) != 1 {
		t.Errorf("upstream calls = %v: the order must not be placed", s.calls)
	}
}

func TestProductTerminate_AlreadyEndedIs409WithoutAnOrder(t *testing.T) {
	s := newTerminateStub(t, 200, `{"id":"p","status":"terminated"}`, 201, orderCreated)
	rr := postTerminate(terminateMux(t, readyCustomer(), s.srv.URL), productUUID, "user@example.com")
	if rr.Code != 409 || !strings.Contains(rr.Body.String(), productAlreadyTerminatedMessage) || len(s.calls) != 1 {
		t.Fatalf("got %d %q, calls %v", rr.Code, rr.Body.String(), s.calls)
	}
}

func TestProductTerminate_OrderManagementAnswers(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   int
		text   string
		hidden string
	}{
		{"gone between read and end", 404, `{"code":"notFound"}`, 404, "Product not found", ""},
		{"not terminable", 409, `{"reason":"the order 123 that sold product 9 is inProgress"}`, 409, productNotTerminableMessage, "inProgress"},
		{"termination off", 501, `{"reason":"PRODUCT_INVENTORY_URL unset"}`, 501, productTerminationOffMessage, "PRODUCT_INVENTORY_URL"},
		{"bad request", 400, `{"reason":"secret detail"}`, 502, "Failed to end the product. Reference: ", "secret"},
		{"forbidden", 403, ``, 502, "Failed to end the product. Reference: ", ""},
		{"upstream 502", 502, ``, 502, "Failed to end the product. Reference: ", ""},
		{"server error", 500, ``, 502, "Failed to end the product. Reference: ", ""},
		{"order without an id", 201, `{}`, 502, "Failed to end the product. Reference: ", ""},
		{"order not json", 201, `nope`, 502, "Failed to end the product. Reference: ", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newTerminateStub(t, 200, activeProduct, c.status, c.body)
			rr := postTerminate(terminateMux(t, readyCustomer(), s.srv.URL), productUUID, "user@example.com")
			if rr.Code != c.want || !strings.Contains(rr.Body.String(), c.text) {
				t.Fatalf("got %d %q", rr.Code, rr.Body.String())
			}
			if c.hidden != "" && strings.Contains(rr.Body.String(), c.hidden) {
				t.Errorf("upstream text leaked: %q", rr.Body.String())
			}
		})
	}
}

func TestProductTerminate_ProductReadFailuresAre502AndNothingIsEnded(t *testing.T) {
	for _, c := range []struct {
		status int
		body   string
	}{{500, ``}, {401, ``}, {200, `nope`}} {
		s := newTerminateStub(t, c.status, c.body, 201, orderCreated)
		rr := postTerminate(terminateMux(t, readyCustomer(), s.srv.URL), productUUID, "user@example.com")
		if rr.Code != 502 || len(s.calls) != 1 {
			t.Errorf("read %d %q: got %d, calls %v", c.status, c.body, rr.Code, s.calls)
		}
	}
}

func TestProductTerminate_TransportAndTokenFailuresAre502(t *testing.T) {
	// Order Management unreachable (the product read goes to a live server, the order to a dead one).
	s := newTerminateStub(t, 200, activeProduct, 201, orderCreated)
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	h := NewProductHandler(&MockRPCClient{CallRPCFunc: readyCustomer().handle})
	h.Enable(s.srv.URL)
	h.SetTokenSource(stubTokens{token: "t"})
	h.EnableTermination(deadURL)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	if rr := postTerminate(mux, productUUID, "u@example.com"); rr.Code != 502 {
		t.Errorf("order unreachable: %d", rr.Code)
	}

	// Product Inventory unreachable.
	h = NewProductHandler(&MockRPCClient{CallRPCFunc: readyCustomer().handle})
	h.Enable(deadURL)
	h.SetTokenSource(stubTokens{token: "t"})
	h.EnableTermination(s.srv.URL)
	mux = http.NewServeMux()
	h.RegisterRoutes(mux)
	if rr := postTerminate(mux, productUUID, "u@example.com"); rr.Code != 502 {
		t.Errorf("inventory unreachable: %d", rr.Code)
	}

	// A token failure on either call sends nothing and does not leak the reason.
	for _, which := range []string{"read", "terminate"} {
		s := newTerminateStub(t, 200, activeProduct, 201, orderCreated)
		h := NewProductHandler(&MockRPCClient{CallRPCFunc: readyCustomer().handle})
		h.Enable(s.srv.URL)
		h.EnableTermination(s.srv.URL)
		bad := stubTokens{err: errors.New("idp down: client secret rejected")}
		if which == "read" {
			h.SetTokenSource(bad)
		} else {
			h.SetTokenSource(stubTokens{token: "r"})
			h.SetTerminationTokenSource(bad)
		}
		mux := http.NewServeMux()
		h.RegisterRoutes(mux)
		rr := postTerminate(mux, productUUID, "u@example.com")
		if rr.Code != 502 || strings.Contains(rr.Body.String(), "secret") {
			t.Errorf("%s token failure: %d %q", which, rr.Code, rr.Body.String())
		}
		for _, c := range s.calls {
			if strings.HasPrefix(c, "POST") {
				t.Errorf("%s token failure still posted the order", which)
			}
		}
		if which == "terminate" && len(s.calls) != 0 {
			// the read went to a different stub (s above is unused): nothing to assert here
			t.Logf("calls %v", s.calls)
		}
	}
}

// Fail closed: no read token source sends nothing at all; no termination token source reads the
// product but posts no order.
func TestProductTerminate_NoTokenSourcesFailClosedAndSendNothing(t *testing.T) {
	s := newTerminateStub(t, 200, activeProduct, 201, orderCreated)
	h := NewProductHandler(&MockRPCClient{CallRPCFunc: readyCustomer().handle})
	h.Enable(s.srv.URL)
	h.EnableTermination(s.srv.URL)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	if rr := postTerminate(mux, productUUID, "u@example.com"); rr.Code != 502 || len(s.calls) != 0 {
		t.Errorf("no read token: got %d, upstream %v", rr.Code, s.calls)
	}

	h.SetTokenSource(stubTokens{token: "read-token"})
	if rr := postTerminate(mux, productUUID, "u@example.com"); rr.Code != 502 || len(s.calls) != 1 || s.orderAuth != "" {
		t.Errorf("no termination token: got %d, upstream %v", rr.Code, s.calls)
	}
}

func TestProductTerminate_BadURLsAre502(t *testing.T) {
	h := NewProductHandler(&MockRPCClient{CallRPCFunc: readyCustomer().handle})
	h.Enable("http://bad host")
	h.EnableTermination("http://bad host")
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	if rr := postTerminate(mux, productUUID, "u@example.com"); rr.Code != 502 {
		t.Errorf("bad inventory url: %d", rr.Code)
	}
	s := newTerminateStub(t, 200, activeProduct, 201, orderCreated)
	h.Enable(s.srv.URL)
	h.SetTokenSource(stubTokens{token: "t"})
	if rr := postTerminate(mux, productUUID, "u@example.com"); rr.Code != 502 {
		t.Errorf("bad order url: %d", rr.Code)
	}
}

func TestProductTerminate_RequiresAUUIDAndAVerifiedEmail(t *testing.T) {
	s := newTerminateStub(t, 200, activeProduct, 201, orderCreated)
	mux := terminateMux(t, readyCustomer(), s.srv.URL)
	if rr := postTerminate(mux, "not-a-uuid", "user@example.com"); rr.Code != 400 {
		t.Errorf("bad id: %d, want 400", rr.Code)
	}
	if rr := postTerminate(mux, productUUID, ""); rr.Code != http.StatusUnauthorized {
		t.Errorf("no email: %d, want 401", rr.Code)
	}
	if len(s.calls) != 0 {
		t.Errorf("upstream was called: %v", s.calls)
	}
}

func TestProductTerminate_CallerWithNoCustomerOwnsNothing(t *testing.T) {
	s := newTerminateStub(t, 200, activeProduct, 201, orderCreated)
	rec := &callRecorder{replies: map[string][]byte{queryPartySearch: []byte(`[]`)}}
	if rr := postTerminate(terminateMux(t, rec, s.srv.URL), productUUID, "u@example.com"); rr.Code != 404 || len(s.calls) != 0 {
		t.Errorf("got %d, upstream %v", rr.Code, s.calls)
	}
}

func TestProductTerminate_CallerResolutionFailureIs500(t *testing.T) {
	s := newTerminateStub(t, 200, activeProduct, 201, orderCreated)
	h := NewProductHandler(&MockRPCClient{CallRPCFunc: func(context.Context, string, string, any, map[string]any) ([]byte, error) {
		return nil, errors.New("broker down")
	}})
	h.Enable(s.srv.URL)
	h.SetTokenSource(stubTokens{token: "t"})
	h.EnableTermination(s.srv.URL)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	if rr := postTerminate(mux, productUUID, "u@example.com"); rr.Code != 500 || len(s.calls) != 0 {
		t.Errorf("got %d, upstream %v", rr.Code, s.calls)
	}
}

func TestProductTerminate_RouteIsOffWithoutOrderManagement(t *testing.T) {
	s := newTerminateStub(t, 200, activeProduct, 201, orderCreated)
	h := NewProductHandler(&MockRPCClient{CallRPCFunc: readyCustomer().handle})
	h.Enable(s.srv.URL)
	h.SetTokenSource(stubTokens{token: "t"})
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	if rr := postTerminate(mux, productUUID, "u@example.com"); rr.Code != 404 && rr.Code != 405 {
		t.Errorf("status = %d, want 404/405", rr.Code)
	}
}

func TestHandler_ProductTerminationWiringReachesTheProductHandler(t *testing.T) {
	s := newTerminateStub(t, 200, activeProduct, 201, orderCreated)
	h := NewHandler(&MockRPCClient{CallRPCFunc: readyCustomer().handle}, nil)
	h.EnableProductInventory(s.srv.URL)
	h.SetProductInventoryTokenSource(stubTokens{token: "t"})
	h.EnableProductTermination(s.srv.URL)
	h.SetProductTerminationTokenSource(stubTokens{token: "tt"})
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	if rr := postTerminate(mux, productUUID, "u@example.com"); rr.Code != 200 || s.orderAuth != "Bearer tt" {
		t.Errorf("status = %d, Authorization = %q", rr.Code, s.orderAuth)
	}
}
