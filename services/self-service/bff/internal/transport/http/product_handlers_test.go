package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// inventoryStub is a Product Inventory that records the requests it gets.
type inventoryStub struct {
	status  int
	body    string
	headers map[string]string
	got     []string
	srv     *httptest.Server
}

func newInventoryStub(t *testing.T, status int, body string) *inventoryStub {
	t.Helper()
	s := &inventoryStub{status: status, body: body, headers: map[string]string{}}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.got = append(s.got, r.URL.RequestURI())
		for k, v := range s.headers {
			w.Header().Set(k, v)
		}
		w.WriteHeader(s.status)
		_, _ = w.Write([]byte(s.body))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func productMux(t *testing.T, rec *callRecorder, baseURL string) *http.ServeMux {
	t.Helper()
	h := NewProductHandler(&MockRPCClient{CallRPCFunc: rec.handle})
	h.Enable(baseURL)
	h.SetTokenSource(stubTokens{token: "t"})
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	return mux
}

func readyCustomer() *callRecorder {
	return &callRecorder{replies: map[string][]byte{
		queryPartySearch:    []byte(`[{"id":"party-1"}]`),
		queryCustomerSearch: []byte(`[{"id":"cust-1","partyId":"party-1"}]`),
	}}
}

func callProducts(mux *http.ServeMux, path, email string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", path, nil)
	if email != "" {
		req = withEmail(req, email)
	}
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	return rr
}

func TestProducts_ListIsScopedToTheVerifiedCustomer(t *testing.T) {
	inv := newInventoryStub(t, 200, `[{"id":"p1"}]`)
	inv.headers["X-Result-Count"] = "1"
	inv.headers["X-Total-Count"] = "41"
	mux := productMux(t, readyCustomer(), inv.srv.URL)

	// A client-supplied relatedParty.id must never reach the service.
	rr := callProducts(mux, "/api/me/products?relatedParty.id=victim&offset=2&limit=5&junk=1", "user@example.com")

	if rr.Code != 200 || rr.Body.String() != `[{"id":"p1"}]` {
		t.Fatalf("got %d %q", rr.Code, rr.Body.String())
	}
	if rr.Header().Get("X-Result-Count") != "1" || rr.Header().Get("X-Total-Count") != "41" || rr.Header().Get("Content-Type") != "application/json" {
		t.Errorf("headers = %v", rr.Header())
	}
	want := "/tmf-api/productInventory/v4/product?limit=5&offset=2&relatedParty.id=cust-1"
	if len(inv.got) != 1 || inv.got[0] != want {
		t.Errorf("upstream = %v, want %s", inv.got, want)
	}
}

func TestProducts_GetIsScopedAndEscaped(t *testing.T) {
	inv := newInventoryStub(t, 200, `{"id":"p1"}`)
	mux := productMux(t, readyCustomer(), inv.srv.URL)

	rr := callProducts(mux, "/api/me/products/p1", "user@example.com")

	if rr.Code != 200 || rr.Body.String() != `{"id":"p1"}` {
		t.Fatalf("got %d %q", rr.Code, rr.Body.String())
	}
	if want := "/tmf-api/productInventory/v4/product/p1?relatedParty.id=cust-1"; inv.got[0] != want {
		t.Errorf("upstream = %s, want %s", inv.got[0], want)
	}

	callProducts(mux, "/api/me/products/a%3Fb%2F..", "user@example.com")
	if want := "/tmf-api/productInventory/v4/product/a%3Fb%2F..?relatedParty.id=cust-1"; inv.got[1] != want {
		t.Errorf("escaped upstream = %s, want %s", inv.got[1], want)
	}
}

func TestProducts_ForeignOrMissingProductIs404(t *testing.T) {
	inv := newInventoryStub(t, 404, `{"code":"notFound","reason":"product not found"}`)
	rr := callProducts(productMux(t, readyCustomer(), inv.srv.URL), "/api/me/products/p9", "user@example.com")

	if rr.Code != 404 || !strings.Contains(rr.Body.String(), "Product not found") {
		t.Fatalf("got %d %q", rr.Code, rr.Body.String())
	}
}

func TestProducts_NeedsAVerifiedEmail(t *testing.T) {
	inv := newInventoryStub(t, 200, `[]`)
	mux := productMux(t, readyCustomer(), inv.srv.URL)
	for _, p := range []string{"/api/me/products", "/api/me/products/p1"} {
		if rr := callProducts(mux, p, ""); rr.Code != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401", p, rr.Code)
		}
	}
	if len(inv.got) != 0 {
		t.Errorf("upstream was called: %v", inv.got)
	}
}

func TestProducts_NoCustomerYet(t *testing.T) {
	cases := map[string]map[string][]byte{
		"no party":    {queryPartySearch: []byte(`[]`)},
		"no customer": {queryPartySearch: []byte(`[{"id":"party-1"}]`), queryCustomerSearch: []byte(`[]`)},
	}
	for name, replies := range cases {
		inv := newInventoryStub(t, 200, `[{"id":"leak"}]`)
		mux := productMux(t, &callRecorder{replies: replies}, inv.srv.URL)

		if rr := callProducts(mux, "/api/me/products", "u@example.com"); rr.Code != 200 || strings.TrimSpace(rr.Body.String()) != "[]" {
			t.Errorf("%s list: %d %q", name, rr.Code, rr.Body.String())
		}
		if rr := callProducts(mux, "/api/me/products/p1", "u@example.com"); rr.Code != 404 {
			t.Errorf("%s get: %d", name, rr.Code)
		}
		if len(inv.got) != 0 {
			t.Errorf("%s: upstream was called: %v", name, inv.got)
		}
	}
}

func TestProducts_ResolutionFailures(t *testing.T) {
	boom := errors.New("broker down")
	cases := map[string]struct {
		rpc  func(key string) ([]byte, error)
		want int
	}{
		"party rpc fails": {func(string) ([]byte, error) { return nil, boom }, 500},
		"timeout":         {func(string) ([]byte, error) { return nil, context.DeadlineExceeded }, 504},
		"customer rpc fails": {func(k string) ([]byte, error) {
			if k == queryPartySearch {
				return []byte(`[{"id":"party-1"}]`), nil
			}
			return nil, boom
		}, 500},
		"customer without id": {func(k string) ([]byte, error) {
			if k == queryPartySearch {
				return []byte(`[{"id":"party-1"}]`), nil
			}
			return []byte(`[{"partyId":"party-1"}]`), nil
		}, 500},
		"customer not an object": {func(k string) ([]byte, error) {
			if k == queryPartySearch {
				return []byte(`[{"id":"party-1"}]`), nil
			}
			return []byte(`["x"]`), nil
		}, 500},
	}
	for name, tc := range cases {
		inv := newInventoryStub(t, 200, `[]`)
		h := NewProductHandler(&MockRPCClient{CallRPCFunc: func(_ context.Context, _, key string, _ any, _ map[string]any) ([]byte, error) {
			return tc.rpc(key)
		}})
		h.Enable(inv.srv.URL)
		h.SetTokenSource(stubTokens{token: "t"})
		mux := http.NewServeMux()
		h.RegisterRoutes(mux)

		if rr := callProducts(mux, "/api/me/products", "u@example.com"); rr.Code != tc.want {
			t.Errorf("%s: status = %d, want %d", name, rr.Code, tc.want)
		}
		if len(inv.got) != 0 {
			t.Errorf("%s: upstream was called", name)
		}
	}
}

func TestProducts_UpstreamFailuresAreAGeneric502(t *testing.T) {
	for _, status := range []int{500, 401, 204} {
		inv := newInventoryStub(t, status, `db password leaked`)
		rr := callProducts(productMux(t, readyCustomer(), inv.srv.URL), "/api/me/products", "u@example.com")
		if rr.Code != http.StatusBadGateway || strings.Contains(rr.Body.String(), "leaked") {
			t.Errorf("upstream %d: got %d %q", status, rr.Code, rr.Body.String())
		}
		var body rpcFailureBody
		if json.Unmarshal(rr.Body.Bytes(), &body) != nil || body.CorrelationID == "" {
			t.Errorf("upstream %d: body %q lacks a correlation id", status, rr.Body.String())
		}
	}
}

func TestProducts_BadPagingIs400(t *testing.T) {
	inv := newInventoryStub(t, 400, `{"code":"badRequest"}`)
	rr := callProducts(productMux(t, readyCustomer(), inv.srv.URL), "/api/me/products?limit=0", "u@example.com")
	if rr.Code != 400 {
		t.Errorf("status = %d, want 400", rr.Code)
	}
}

func TestProducts_UnreachableAndUnreadableUpstream(t *testing.T) {
	inv := newInventoryStub(t, 200, `[]`)
	url := inv.srv.URL
	inv.srv.Close()
	if rr := callProducts(productMux(t, readyCustomer(), url), "/api/me/products", "u@example.com"); rr.Code != 502 {
		t.Errorf("closed upstream: %d, want 502", rr.Code)
	}
	// a body that ends early: Content-Length larger than what is sent
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "10")
		_, _ = w.Write([]byte("[]"))
	}))
	defer srv.Close()
	if rr := callProducts(productMux(t, readyCustomer(), srv.URL), "/api/me/products", "u@example.com"); rr.Code != 502 {
		t.Errorf("truncated body: %d, want 502", rr.Code)
	}
	// an unparsable base URL cannot even build the request
	if rr := callProducts(productMux(t, readyCustomer(), "http://bad host"), "/api/me/products", "u@example.com"); rr.Code != 502 {
		t.Errorf("bad url: %d, want 502", rr.Code)
	}
}

func TestProducts_RoutesAreOffWithoutAnInventoryURL(t *testing.T) {
	mux := productMux(t, readyCustomer(), "")
	if rr := callProducts(mux, "/api/me/products", "u@example.com"); rr.Code != 404 {
		t.Errorf("status = %d, want 404", rr.Code)
	}
}

func TestHandler_EnableProductInventoryRegistersTheRoutes(t *testing.T) {
	inv := newInventoryStub(t, 200, `[]`)
	h := NewHandler(&MockRPCClient{CallRPCFunc: readyCustomer().handle}, nil)
	h.EnableProductInventory(inv.srv.URL)
	h.SetProductInventoryTokenSource(stubTokens{token: "t"})
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	if rr := callProducts(mux, "/api/me/products", "u@example.com"); rr.Code != 200 {
		t.Errorf("status = %d, want 200", rr.Code)
	}
}

func TestProducts_ReadAsTheBFFWithItsServiceToken(t *testing.T) {
	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()
	h := NewProductHandler(&MockRPCClient{CallRPCFunc: readyCustomer().handle})
	h.Enable(srv.URL)
	h.SetTokenSource(stubTokens{token: "svc-token"})
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	for _, path := range []string{"/api/me/products", "/api/me/products/p1"} {
		if rr := callProducts(mux, path, "u@example.com"); rr.Code != 200 {
			t.Fatalf("%s: status = %d", path, rr.Code)
		}
	}
	if len(auth) != 2 || auth[0] != "Bearer svc-token" || auth[1] != "Bearer svc-token" {
		t.Errorf("upstream Authorization = %v, want the service token (never the caller's)", auth)
	}
}

func TestProducts_ATokenFailureIsAGeneric502AndNothingIsSent(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ }))
	defer srv.Close()
	h := NewProductHandler(&MockRPCClient{CallRPCFunc: readyCustomer().handle})
	h.Enable(srv.URL)
	h.SetTokenSource(stubTokens{err: errors.New("idp down: client secret rejected")})
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	rr := callProducts(mux, "/api/me/products", "u@example.com")
	if rr.Code != http.StatusBadGateway || strings.Contains(rr.Body.String(), "secret") || calls != 0 {
		t.Errorf("got %d %q with %d upstream calls", rr.Code, rr.Body.String(), calls)
	}
}

// Fail closed: the handler enabled without a token source never calls Product Inventory.
func TestProducts_NoTokenSourceFailsClosedAndSendsNothing(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ }))
	defer srv.Close()
	h := NewProductHandler(&MockRPCClient{CallRPCFunc: readyCustomer().handle})
	h.Enable(srv.URL)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	for _, path := range []string{"/api/me/products", "/api/me/products/p1"} {
		if rr := callProducts(mux, path, "u@example.com"); rr.Code != http.StatusBadGateway {
			t.Errorf("%s: status = %d, want 502", path, rr.Code)
		}
	}
	if calls != 0 {
		t.Errorf("Product Inventory was called %d times without a token source", calls)
	}
}

func TestHandler_SetProductInventoryTokenSourceReachesTheProductHandler(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()
	h := NewHandler(&MockRPCClient{CallRPCFunc: readyCustomer().handle}, nil)
	h.EnableProductInventory(srv.URL)
	h.SetProductInventoryTokenSource(stubTokens{token: "t"})
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	if rr := callProducts(mux, "/api/me/products", "u@example.com"); rr.Code != 200 || got != "Bearer t" {
		t.Errorf("status = %d, Authorization = %q", rr.Code, got)
	}
}
