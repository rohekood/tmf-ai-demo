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

// omStub is Order Management: it serves the order (GET) and answers the cancel (POST) with its own status.
type omStub struct {
	srv          *httptest.Server
	orderStatus  int
	orderBody    string
	cancelStatus int
	cancelBody   string
	calls        []string
	cancelAuth   string
	readAuth     string
	cancelIn     map[string]any
}

func newOMStub(t *testing.T, orderStatus int, orderBody string, cancelStatus int, cancelBody string) *omStub {
	t.Helper()
	s := &omStub{orderStatus: orderStatus, orderBody: orderBody, cancelStatus: cancelStatus, cancelBody: cancelBody}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.calls = append(s.calls, r.Method+" "+r.URL.Path)
		if r.Method == http.MethodPost {
			s.cancelAuth = r.Header.Get("Authorization")
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &s.cancelIn)
			w.WriteHeader(s.cancelStatus)
			_, _ = w.Write([]byte(s.cancelBody))
			return
		}
		s.readAuth = r.Header.Get("Authorization")
		w.WriteHeader(s.orderStatus)
		_, _ = w.Write([]byte(s.orderBody))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func cancelMux(t *testing.T, rec *callRecorder, baseURL string) *http.ServeMux {
	t.Helper()
	h := NewMeOrderHandler(&MockRPCClient{CallRPCFunc: rec.handle})
	h.Enable(baseURL)
	h.SetTokenSource(stubTokens{token: "read-token"})
	h.SetCancelTokenSource(stubTokens{token: "cancel-token"})
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	return mux
}

func postCancel(mux *http.ServeMux, id, email string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/me/orders/"+id+"/cancel", nil)
	if email != "" {
		req = withEmail(req, email)
	}
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	return rr
}

const cancelOK = `{"id":"c1","state":"done","type":"CancelProductOrder"}`

func TestMeOrderCancel_OwnerCancelsAsTheBFFWithTheCancelScope(t *testing.T) {
	om := newOMStub(t, 200, ownedOrder, 201, cancelOK)
	rr := postCancel(cancelMux(t, readyCustomer(), om.srv.URL), orderID, "user@example.com")

	var got orderCancelled
	if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &got) != nil || got.ID != orderID || got.State != "cancelled" {
		t.Fatalf("got %d %q", rr.Code, rr.Body.String())
	}
	if len(om.calls) != 2 || om.calls[1] != "POST "+cancelProductOrderPath {
		t.Errorf("upstream calls = %v", om.calls)
	}
	if om.readAuth != "Bearer read-token" || om.cancelAuth != "Bearer cancel-token" {
		t.Errorf("read auth %q, cancel auth %q: each call must carry its own service token", om.readAuth, om.cancelAuth)
	}
	po, _ := om.cancelIn["productOrder"].(map[string]any)
	if po["id"] != orderID || om.cancelIn["cancellationReason"] != customerCancelReason {
		t.Errorf("cancel body = %v", om.cancelIn)
	}
}

func TestMeOrderCancel_AnotherCustomersOrderIs404AndIsNeverCancelled(t *testing.T) {
	for name, body := range map[string]string{
		"other customer": `{"id":"x","relatedParty":[{"id":"cust-2","role":"customer"}]}`,
		"no party":       `{"id":"x"}`,
		"unparsable":     `<html>`,
	} {
		om := newOMStub(t, 200, body, 201, cancelOK)
		rr := postCancel(cancelMux(t, readyCustomer(), om.srv.URL), orderID, "user@example.com")
		if rr.Code != 404 || !strings.Contains(rr.Body.String(), "Order not found") || len(om.calls) != 1 {
			t.Errorf("%s: got %d %q, upstream %v", name, rr.Code, rr.Body.String(), om.calls)
		}
	}
}

func TestMeOrderCancel_UnknownOrderIs404(t *testing.T) {
	om := newOMStub(t, 404, `{}`, 201, cancelOK)
	rr := postCancel(cancelMux(t, readyCustomer(), om.srv.URL), orderID, "user@example.com")
	if rr.Code != 404 || len(om.calls) != 1 {
		t.Fatalf("got %d, upstream %v", rr.Code, om.calls)
	}
}

func TestMeOrderCancel_OrderGoneBetweenReadAndCancelIs404(t *testing.T) {
	om := newOMStub(t, 200, ownedOrder, 404, `{"code":"notFound"}`)
	rr := postCancel(cancelMux(t, readyCustomer(), om.srv.URL), orderID, "user@example.com")
	if rr.Code != 404 || !strings.Contains(rr.Body.String(), "Order not found") {
		t.Fatalf("got %d %q", rr.Code, rr.Body.String())
	}
}

func TestMeOrderCancel_NotCancellableIs409WithAFixedMessage(t *testing.T) {
	om := newOMStub(t, 200, ownedOrder, 409, `{"code":"conflict","reason":"order cannot be cancelled: its service order is completed"}`)
	rr := postCancel(cancelMux(t, readyCustomer(), om.srv.URL), orderID, "user@example.com")
	var body rpcFailureBody
	if rr.Code != 409 || json.Unmarshal(rr.Body.Bytes(), &body) != nil || body.Error != orderNotCancellableMessage ||
		body.CorrelationID == "" || strings.Contains(rr.Body.String(), "service order") {
		t.Fatalf("got %d %q", rr.Code, rr.Body.String())
	}
}

func TestMeOrderCancel_OtherUpstreamAnswersAreAGeneric502(t *testing.T) {
	for _, status := range []int{500, 403, 401, 400, 204} {
		om := newOMStub(t, 200, ownedOrder, status, `db password leaked`)
		rr := postCancel(cancelMux(t, readyCustomer(), om.srv.URL), orderID, "u@example.com")
		var body rpcFailureBody
		if rr.Code != http.StatusBadGateway || strings.Contains(rr.Body.String(), "leaked") ||
			json.Unmarshal(rr.Body.Bytes(), &body) != nil || body.CorrelationID == "" || !strings.Contains(body.Error, "cancel") {
			t.Errorf("cancel answered %d: got %d %q", status, rr.Code, rr.Body.String())
		}
	}
}

func TestMeOrderCancel_ReadFailuresAreA502AndNothingIsCancelled(t *testing.T) {
	for _, status := range []int{500, 401, 204} {
		om := newOMStub(t, status, `x`, 201, cancelOK)
		rr := postCancel(cancelMux(t, readyCustomer(), om.srv.URL), orderID, "u@example.com")
		if rr.Code != 502 || len(om.calls) != 1 {
			t.Errorf("read %d: got %d, upstream %v", status, rr.Code, om.calls)
		}
	}
	// The read itself failing (unreachable).
	om := newOMStub(t, 200, ownedOrder, 201, cancelOK)
	url := om.srv.URL
	om.srv.Close()
	if rr := postCancel(cancelMux(t, readyCustomer(), url), orderID, "u@example.com"); rr.Code != 502 {
		t.Errorf("unreachable: %d", rr.Code)
	}
}

func TestMeOrderCancel_TransportFailuresOfTheCancelAre502(t *testing.T) {
	// The cancel connection breaks after the order was read.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(ownedOrder))
			return
		}
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("{}"))
	}))
	defer srv.Close()
	if rr := postCancel(cancelMux(t, readyCustomer(), srv.URL), orderID, "u@example.com"); rr.Code != 502 {
		t.Errorf("truncated reply: %d", rr.Code)
	}
	hijack := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(ownedOrder))
			return
		}
		conn, _, _ := w.(http.Hijacker).Hijack()
		_ = conn.Close()
	}))
	defer hijack.Close()
	if rr := postCancel(cancelMux(t, readyCustomer(), hijack.URL), orderID, "u@example.com"); rr.Code != 502 {
		t.Errorf("dropped connection: %d", rr.Code)
	}
}

func TestMeOrderCancel_ATokenFailureSendsNoCancel(t *testing.T) {
	om := newOMStub(t, 200, ownedOrder, 201, cancelOK)
	h := NewMeOrderHandler(&MockRPCClient{CallRPCFunc: readyCustomer().handle})
	h.Enable(om.srv.URL)
	h.SetTokenSource(stubTokens{token: "t"})
	h.SetCancelTokenSource(stubTokens{err: errors.New("idp down: client secret rejected")})
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	rr := postCancel(mux, orderID, "u@example.com")
	if rr.Code != 502 || strings.Contains(rr.Body.String(), "secret") || len(om.calls) != 1 {
		t.Errorf("got %d %q, upstream %v", rr.Code, rr.Body.String(), om.calls)
	}
}

// Fail closed: without a cancel token source nothing is posted; without a read token source the
// order is not even read.
func TestMeOrderCancel_NoTokenSourceFailsClosedAndSendsNothing(t *testing.T) {
	om := newOMStub(t, 200, ownedOrder, 201, cancelOK)
	h := NewMeOrderHandler(&MockRPCClient{CallRPCFunc: readyCustomer().handle})
	h.Enable(om.srv.URL)
	h.SetTokenSource(stubTokens{token: "read-token"})
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	if rr := postCancel(mux, orderID, "u@example.com"); rr.Code != 502 || len(om.calls) != 1 || om.cancelAuth != "" {
		t.Errorf("no cancel token: got %d, upstream %v", rr.Code, om.calls)
	}

	om = newOMStub(t, 200, ownedOrder, 201, cancelOK)
	h = NewMeOrderHandler(&MockRPCClient{CallRPCFunc: readyCustomer().handle})
	h.Enable(om.srv.URL)
	h.SetCancelTokenSource(stubTokens{token: "cancel-token"})
	mux = http.NewServeMux()
	h.RegisterRoutes(mux)
	if rr := postCancel(mux, orderID, "u@example.com"); rr.Code != 502 || len(om.calls) != 0 {
		t.Errorf("no read token: got %d, upstream %v", rr.Code, om.calls)
	}
}

func TestMeOrderCancel_BadURLIs502(t *testing.T) {
	if rr := postCancel(cancelMux(t, readyCustomer(), "http://bad host"), orderID, "u@example.com"); rr.Code != 502 {
		t.Errorf("bad url: %d", rr.Code)
	}
}

func TestMeOrderCancel_CancelRequestBuildFailureIs502(t *testing.T) {
	h := NewMeOrderHandler(&MockRPCClient{})
	h.Enable("http://bad host")
	h.SetTokenSource(stubTokens{token: "t"})
	if _, _, err := h.requestCancel(t.Context(), orderID); err == nil {
		t.Error("want an error for a URL that cannot be built")
	}
}

func TestMeOrderCancel_RequiresAUUIDAndAVerifiedEmail(t *testing.T) {
	om := newOMStub(t, 200, ownedOrder, 201, cancelOK)
	mux := cancelMux(t, readyCustomer(), om.srv.URL)
	if rr := postCancel(mux, "not-a-uuid", "user@example.com"); rr.Code != 400 {
		t.Errorf("bad id: %d, want 400", rr.Code)
	}
	if rr := postCancel(mux, orderID, ""); rr.Code != http.StatusUnauthorized {
		t.Errorf("no email: %d, want 401", rr.Code)
	}
	if len(om.calls) != 0 {
		t.Errorf("upstream was called: %v", om.calls)
	}
}

func TestMeOrderCancel_CallerWithNoCustomerOwnsNothing(t *testing.T) {
	om := newOMStub(t, 200, ownedOrder, 201, cancelOK)
	rec := &callRecorder{replies: map[string][]byte{queryPartySearch: []byte(`[]`)}}
	rr := postCancel(cancelMux(t, rec, om.srv.URL), orderID, "u@example.com")
	// The order is read (and the answer dropped) so that this 404 costs what a foreign order's costs; nothing is cancelled.
	if rr.Code != 404 || len(om.calls) != 1 || om.calls[0] != "GET "+productOrderPath+"/"+orderID {
		t.Errorf("got %d, upstream %v", rr.Code, om.calls)
	}
}

func TestMeOrderCancel_CallerWithNoCustomerGetsTheSame404WhateverTheLookupAnswers(t *testing.T) {
	notFound := func(rr *httptest.ResponseRecorder) string {
		var b rpcFailureBody
		_ = json.Unmarshal(rr.Body.Bytes(), &b)
		return rr.Result().Status + " " + b.Error
	}
	want := notFound(postCancel(cancelMux(t, readyCustomer(), newOMStub(t, 200, `{"id":"x"}`, 201, cancelOK).srv.URL), orderID, "u@example.com"))
	for _, status := range []int{200, 404, 500} {
		om := newOMStub(t, status, ownedOrder, 201, cancelOK)
		rec := &callRecorder{replies: map[string][]byte{queryPartySearch: []byte(`[]`)}}
		rr := postCancel(cancelMux(t, rec, om.srv.URL), orderID, "u@example.com")
		if notFound(rr) != want || len(om.calls) != 1 {
			t.Errorf("lookup %d: got %d %q, upstream %v", status, rr.Code, rr.Body.String(), om.calls)
		}
	}
	// An unreachable Order Management changes nothing for a caller with no customer either.
	dead := newOMStub(t, 200, ownedOrder, 201, cancelOK)
	dead.srv.Close()
	rec := &callRecorder{replies: map[string][]byte{queryPartySearch: []byte(`[]`)}}
	if rr := postCancel(cancelMux(t, rec, dead.srv.URL), orderID, "u@example.com"); notFound(rr) != want {
		t.Errorf("unreachable: got %d %q", rr.Code, rr.Body.String())
	}
}

// Order Management answers a repeat cancel of a cancelled order 201 again (idempotent, ARCHITECTURE s.1.5),
// and the BFF relays it as the same 200 {state: cancelled}: a double click, a retry after a lost answer and a
// second tab all end on the same page, not on an error.
func TestMeOrderCancel_RepeatCancelOfACancelledOrderIsTheSame200(t *testing.T) {
	om := newOMStub(t, 200, ownedOrder, 201, cancelOK)
	mux := cancelMux(t, readyCustomer(), om.srv.URL)
	first := postCancel(mux, orderID, "user@example.com")
	second := postCancel(mux, orderID, "user@example.com")
	var got orderCancelled
	if second.Code != 200 || json.Unmarshal(second.Body.Bytes(), &got) != nil || got.ID != orderID || got.State != "cancelled" {
		t.Fatalf("repeat: got %d %q", second.Code, second.Body.String())
	}
	if first.Code != second.Code || first.Body.String() != second.Body.String() {
		t.Errorf("first %d %q differs from repeat %d %q", first.Code, first.Body.String(), second.Code, second.Body.String())
	}
	if len(om.calls) != 4 {
		t.Errorf("each cancel reads then cancels: upstream %v", om.calls)
	}
}

func TestMeOrderCancel_CallerResolutionFailureIs500(t *testing.T) {
	om := newOMStub(t, 200, ownedOrder, 201, cancelOK)
	h := NewMeOrderHandler(&MockRPCClient{CallRPCFunc: func(context.Context, string, string, any, map[string]any) ([]byte, error) {
		return nil, errors.New("broker down")
	}})
	h.Enable(om.srv.URL)
	h.SetTokenSource(stubTokens{token: "t"})
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	if rr := postCancel(mux, orderID, "u@example.com"); rr.Code != 500 || len(om.calls) != 0 {
		t.Errorf("got %d, upstream %v", rr.Code, om.calls)
	}
}

func TestMeOrderCancel_RouteIsOffWithoutAnOrderManagementURL(t *testing.T) {
	if rr := postCancel(cancelMux(t, readyCustomer(), ""), orderID, "u@example.com"); rr.Code != 404 && rr.Code != 405 {
		t.Errorf("status = %d, want 404/405", rr.Code)
	}
}

func TestHandler_SetOrderCancelTokenSourceReachesTheOrderHandler(t *testing.T) {
	om := newOMStub(t, 200, ownedOrder, 201, cancelOK)
	h := NewHandler(&MockRPCClient{CallRPCFunc: readyCustomer().handle}, nil)
	h.EnableOrderManagement(om.srv.URL)
	h.SetOrderManagementTokenSource(stubTokens{token: "t"})
	h.SetOrderCancelTokenSource(stubTokens{token: "ct"})
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	req := withEmail(httptest.NewRequest(http.MethodPost, "/api/me/orders/"+orderID+"/cancel", nil), "u@example.com")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != 200 || om.cancelAuth != "Bearer ct" {
		t.Errorf("status = %d, Authorization = %q", rr.Code, om.cancelAuth)
	}
}
