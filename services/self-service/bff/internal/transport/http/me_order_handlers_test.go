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

const (
	orderID    = "6f1d2c3e-1111-4222-8333-444455556666"
	ownedOrder = `{"id":"` + orderID + `","relatedParty":[{"id":"cust-1","role":"customer"}],` +
		`"orderTotalPrice":[{"priceType":"recurring","amount":95.88},{"priceType":"oneTime","amount":60}]}`
)

func orderMux(t *testing.T, rec *callRecorder, baseURL string) *http.ServeMux {
	t.Helper()
	h := NewMeOrderHandler(&MockRPCClient{CallRPCFunc: rec.handle})
	h.Enable(baseURL)
	h.SetTokenSource(stubTokens{token: "t"})
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	return mux
}

func TestMeOrders_OwnerReadsTheOrder(t *testing.T) {
	om := newInventoryStub(t, 200, ownedOrder)
	rr := callProducts(orderMux(t, readyCustomer(), om.srv.URL), "/api/me/orders/"+orderID, "user@example.com")

	if rr.Code != 200 || rr.Body.String() != ownedOrder || rr.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("got %d %q %v", rr.Code, rr.Body.String(), rr.Header())
	}
	if want := "/tmf-api/productOrderingManagement/v4/productOrder/" + orderID; len(om.got) != 1 || om.got[0] != want {
		t.Errorf("upstream = %v, want %s", om.got, want)
	}
}

func TestMeOrders_NonCanonicalIdsReachUpstreamCanonical(t *testing.T) {
	want := "/tmf-api/productOrderingManagement/v4/productOrder/" + orderID
	hex := strings.ReplaceAll(orderID, "-", "")
	for name, raw := range map[string]string{
		"32 hex": hex, "urn": "urn:uuid:" + orderID, "braced": "%7B" + orderID + "%7D", "upper": strings.ToUpper(orderID),
	} {
		om := newInventoryStub(t, 200, ownedOrder)
		rr := callProducts(orderMux(t, readyCustomer(), om.srv.URL), "/api/me/orders/"+raw, "user@example.com")
		if rr.Code != 200 || len(om.got) != 1 || om.got[0] != want {
			t.Errorf("%s: got %d, upstream %v, want %s", name, rr.Code, om.got, want)
		}
	}
}

func TestMeOrders_AnotherCustomersOrderIs404(t *testing.T) {
	// The caller is cust-1; the order belongs to cust-2 (or has no customer, or only a non-customer party).
	for name, body := range map[string]string{
		"other customer":  `{"id":"x","relatedParty":[{"id":"cust-2","role":"customer"}]}`,
		"wrong role":      `{"id":"x","relatedParty":[{"id":"cust-1","role":"seller"}]}`,
		"no party":        `{"id":"x"}`,
		"not an object":   `["x"]`,
		"unparsable body": `<html>`,
	} {
		om := newInventoryStub(t, 200, body)
		rr := callProducts(orderMux(t, readyCustomer(), om.srv.URL), "/api/me/orders/"+orderID, "user@example.com")
		if rr.Code != 404 || !strings.Contains(rr.Body.String(), "Order not found") || strings.Contains(rr.Body.String(), "cust-2") {
			t.Errorf("%s: got %d %q", name, rr.Code, rr.Body.String())
		}
	}
}

func TestMeOrders_MissingOrderIs404(t *testing.T) {
	om := newInventoryStub(t, 404, `{"code":"notFound"}`)
	rr := callProducts(orderMux(t, readyCustomer(), om.srv.URL), "/api/me/orders/"+orderID, "user@example.com")
	if rr.Code != 404 || !strings.Contains(rr.Body.String(), "Order not found") {
		t.Fatalf("got %d %q", rr.Code, rr.Body.String())
	}
}

func TestMeOrders_RequiresAUUIDAndAVerifiedEmail(t *testing.T) {
	om := newInventoryStub(t, 200, ownedOrder)
	mux := orderMux(t, readyCustomer(), om.srv.URL)
	if rr := callProducts(mux, "/api/me/orders/not-a-uuid", "user@example.com"); rr.Code != 400 {
		t.Errorf("bad id: %d, want 400", rr.Code)
	}
	if rr := callProducts(mux, "/api/me/orders/"+orderID, ""); rr.Code != http.StatusUnauthorized {
		t.Errorf("no email: %d, want 401", rr.Code)
	}
	if len(om.got) != 0 {
		t.Errorf("upstream was called: %v", om.got)
	}
}

func TestMeOrders_NoCustomerYetOwnsNothing(t *testing.T) {
	for name, replies := range map[string]map[string][]byte{
		"no party":    {queryPartySearch: []byte(`[]`)},
		"no customer": {queryPartySearch: []byte(`[{"id":"party-1"}]`), queryCustomerSearch: []byte(`[]`)},
	} {
		om := newInventoryStub(t, 200, ownedOrder)
		rr := callProducts(orderMux(t, &callRecorder{replies: replies}, om.srv.URL), "/api/me/orders/"+orderID, "u@example.com")
		// The order is still looked up (and the answer dropped) so that a caller with no customer is not
		// answered measurably faster than one whose order is foreign or unknown.
		if rr.Code != 404 || len(om.got) != 1 || strings.Contains(rr.Body.String(), "cust-") {
			t.Errorf("%s: %d, upstream %v", name, rr.Code, om.got)
		}
	}
}

func TestMeOrders_CallerResolutionFailure(t *testing.T) {
	om := newInventoryStub(t, 200, ownedOrder)
	h := NewMeOrderHandler(&MockRPCClient{CallRPCFunc: func(context.Context, string, string, any, map[string]any) ([]byte, error) {
		return nil, errors.New("broker down")
	}})
	h.Enable(om.srv.URL)
	h.SetTokenSource(stubTokens{token: "t"})
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	if rr := callProducts(mux, "/api/me/orders/"+orderID, "u@example.com"); rr.Code != 500 || len(om.got) != 0 {
		t.Errorf("got %d, upstream %v", rr.Code, om.got)
	}
}

func TestMeOrders_UpstreamFailuresAreAGeneric502(t *testing.T) {
	for _, status := range []int{500, 401, 204} {
		om := newInventoryStub(t, status, `db password leaked`)
		rr := callProducts(orderMux(t, readyCustomer(), om.srv.URL), "/api/me/orders/"+orderID, "u@example.com")
		var body rpcFailureBody
		if rr.Code != http.StatusBadGateway || strings.Contains(rr.Body.String(), "leaked") ||
			json.Unmarshal(rr.Body.Bytes(), &body) != nil || body.CorrelationID == "" {
			t.Errorf("upstream %d: got %d %q", status, rr.Code, rr.Body.String())
		}
	}
}

func TestMeOrders_UnreachableTruncatedAndBadURL(t *testing.T) {
	om := newInventoryStub(t, 200, ownedOrder)
	url := om.srv.URL
	om.srv.Close()
	if rr := callProducts(orderMux(t, readyCustomer(), url), "/api/me/orders/"+orderID, "u@example.com"); rr.Code != 502 {
		t.Errorf("closed upstream: %d, want 502", rr.Code)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("{}"))
	}))
	defer srv.Close()
	if rr := callProducts(orderMux(t, readyCustomer(), srv.URL), "/api/me/orders/"+orderID, "u@example.com"); rr.Code != 502 {
		t.Errorf("truncated body: %d, want 502", rr.Code)
	}
	if rr := callProducts(orderMux(t, readyCustomer(), "http://bad host"), "/api/me/orders/"+orderID, "u@example.com"); rr.Code != 502 {
		t.Errorf("bad url: %d, want 502", rr.Code)
	}
}

func TestMeOrders_RouteIsOffWithoutAnOrderManagementURL(t *testing.T) {
	if rr := callProducts(orderMux(t, readyCustomer(), ""), "/api/me/orders/"+orderID, "u@example.com"); rr.Code != 404 {
		t.Errorf("status = %d, want 404", rr.Code)
	}
}

func TestHandler_EnableOrderManagementRegistersTheRoute(t *testing.T) {
	om := newInventoryStub(t, 200, ownedOrder)
	h := NewHandler(&MockRPCClient{CallRPCFunc: readyCustomer().handle}, nil)
	h.EnableOrderManagement(om.srv.URL)
	h.SetOrderManagementTokenSource(stubTokens{token: "t"})
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	if rr := callProducts(mux, "/api/me/orders/"+orderID, "u@example.com"); rr.Code != 200 {
		t.Errorf("status = %d, want 200", rr.Code)
	}
}

type stubTokens struct {
	token string
	err   error
}

func (s stubTokens) Token(context.Context) (string, error) { return s.token, s.err }

func TestMeOrders_ReadsAsTheBFFWithItsServiceToken(t *testing.T) {
	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(ownedOrder))
	}))
	defer srv.Close()
	h := NewMeOrderHandler(&MockRPCClient{CallRPCFunc: readyCustomer().handle})
	h.Enable(srv.URL)
	h.SetTokenSource(stubTokens{token: "svc-token"})
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	if rr := callProducts(mux, "/api/me/orders/"+orderID, "u@example.com"); rr.Code != 200 {
		t.Fatalf("status = %d", rr.Code)
	}
	if len(auth) != 1 || auth[0] != "Bearer svc-token" {
		t.Errorf("upstream Authorization = %v, want the service token (never the caller's)", auth)
	}
}

func TestMeOrders_ATokenFailureIsAGeneric502AndNothingIsSent(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ }))
	defer srv.Close()
	h := NewMeOrderHandler(&MockRPCClient{CallRPCFunc: readyCustomer().handle})
	h.Enable(srv.URL)
	h.SetTokenSource(stubTokens{err: errors.New("idp down: client secret rejected")})
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	rr := callProducts(mux, "/api/me/orders/"+orderID, "u@example.com")
	if rr.Code != http.StatusBadGateway || strings.Contains(rr.Body.String(), "secret") || calls != 0 {
		t.Errorf("got %d %q with %d upstream calls", rr.Code, rr.Body.String(), calls)
	}
}

// Fail closed: the handler enabled without a token source never calls Order Management.
func TestMeOrders_NoTokenSourceFailsClosedAndSendsNothing(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ }))
	defer srv.Close()
	h := NewMeOrderHandler(&MockRPCClient{CallRPCFunc: readyCustomer().handle})
	h.Enable(srv.URL)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	if rr := callProducts(mux, "/api/me/orders/"+orderID, "u@example.com"); rr.Code != http.StatusBadGateway || calls != 0 {
		t.Errorf("got %d with %d upstream calls, want 502 and none", rr.Code, calls)
	}
}

func TestHandler_SetOrderManagementTokenSourceReachesTheOrderHandler(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(ownedOrder))
	}))
	defer srv.Close()
	h := NewHandler(&MockRPCClient{CallRPCFunc: readyCustomer().handle}, nil)
	h.EnableOrderManagement(srv.URL)
	h.SetOrderManagementTokenSource(stubTokens{token: "t"})
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	if rr := callProducts(mux, "/api/me/orders/"+orderID, "u@example.com"); rr.Code != 200 || got != "Bearer t" {
		t.Errorf("status = %d, Authorization = %q", rr.Code, got)
	}
}
