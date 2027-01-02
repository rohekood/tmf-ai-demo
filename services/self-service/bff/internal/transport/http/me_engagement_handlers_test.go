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

type engagementStub struct {
	status  int
	body    string
	headers map[string]string
	got     []string
	auth    []string
	srv     *httptest.Server
}

func newEngagementStub(t *testing.T, status int, body string) *engagementStub {
	t.Helper()
	s := &engagementStub{status: status, body: body, headers: map[string]string{}}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.got = append(s.got, r.URL.RequestURI())
		s.auth = append(s.auth, r.Header.Get("Authorization"))
		for k, v := range s.headers {
			w.Header().Set(k, v)
		}
		w.WriteHeader(s.status)
		_, _ = w.Write([]byte(s.body))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func engagementMux(rpc RPCClient, baseURL string, ts TokenSource) *http.ServeMux {
	h := NewEngagementHandler(rpc)
	h.Enable(baseURL)
	h.SetTokenSource(ts)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	return mux
}

func readyEngagementMux(baseURL string) *http.ServeMux {
	return engagementMux(&MockRPCClient{CallRPCFunc: readyCustomer().handle}, baseURL, stubTokens{token: "eng-token"})
}

const messagesReply = `[
 {"id":"m2","messageType":"email","state":"completed","subject":"Order shipped","content":"On its way","receiver":[{"id":"cust-1"}],"sender":{"id":"x"},"characteristic":[{"name":"orderId","value":"o-1"}],"sendTime":"2027-01-02T10:00:00Z","createdDate":"2027-01-02T09:59:00Z"},
 {"id":"m1","messageType":"email","state":"failed","subject":"Order received","content":"Thanks","createdDate":"2027-01-01T09:59:00Z"}]`

func TestEngagement_NotificationsAreScopedToTheVerifiedCustomer(t *testing.T) {
	st := newEngagementStub(t, 200, messagesReply)
	st.headers["X-Total-Count"] = "2"
	mux := readyEngagementMux(st.srv.URL)

	// A client-supplied receiver.id must never reach the service.
	rr := callProducts(mux, "/api/me/notifications?receiver.id=victim&customerId=victim&offset=2&limit=5&junk=1", "user@example.com")

	if rr.Code != 200 {
		t.Fatalf("got %d %q", rr.Code, rr.Body.String())
	}
	var got struct {
		Notifications []notificationJSON `json:"notifications"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Notifications) != 2 || got.Notifications[0].ID != "m2" || got.Notifications[0].State != "completed" ||
		got.Notifications[0].SendTime == nil || got.Notifications[1].State != "failed" || got.Notifications[1].SendTime != nil {
		t.Errorf("notifications = %+v", got.Notifications)
	}
	if strings.Contains(rr.Body.String(), "receiver") || strings.Contains(rr.Body.String(), "o-1") {
		t.Errorf("internal fields leaked: %s", rr.Body.String())
	}
	if rr.Header().Get("X-Total-Count") != "2" {
		t.Errorf("X-Total-Count = %q", rr.Header().Get("X-Total-Count"))
	}
	want := "/tmf-api/communicationManagement/v4/communicationMessage?limit=5&offset=2&receiver.id=cust-1"
	if len(st.got) != 1 || st.got[0] != want {
		t.Errorf("upstream = %v, want %s", st.got, want)
	}
	if st.auth[0] != "Bearer eng-token" {
		t.Errorf("upstream Authorization = %q, want the service token", st.auth[0])
	}
}

func TestEngagement_NotificationsWithoutTotalHeader(t *testing.T) {
	st := newEngagementStub(t, 200, `[]`)
	rr := callProducts(readyEngagementMux(st.srv.URL), "/api/me/notifications", "user@example.com")
	if rr.Code != 200 || strings.TrimSpace(rr.Body.String()) != `{"notifications":[]}` || rr.Header().Get("X-Total-Count") != "" {
		t.Errorf("got %d %q %v", rr.Code, rr.Body.String(), rr.Header())
	}
}

func TestEngagement_LoyaltyIsScopedToTheVerifiedCustomer(t *testing.T) {
	st := newEngagementStub(t, 200, `[{"id":"a1","status":"active","relatedParty":[{"id":"cust-1"}],"balance":{"amount":120,"unit":"point"},"createdDate":"2027-01-01T00:00:00Z","lastUpdate":"2027-01-02T00:00:00Z"}]`)
	rr := callProducts(readyEngagementMux(st.srv.URL), "/api/me/loyalty?relatedParty.id=victim", "user@example.com")

	if rr.Code != 200 {
		t.Fatalf("got %d %q", rr.Code, rr.Body.String())
	}
	var got struct {
		Account *loyaltyAccountJSON `json:"account"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Account == nil || got.Account.Balance.Amount != 120 || got.Account.Balance.Unit != "point" || got.Account.LastUpdate != "2027-01-02T00:00:00Z" {
		t.Errorf("account = %+v", got.Account)
	}
	if want := "/tmf-api/loyaltyManagement/v4/loyaltyAccount?relatedParty.id=cust-1"; len(st.got) != 1 || st.got[0] != want {
		t.Errorf("upstream = %v, want %s", st.got, want)
	}
}

func TestEngagement_LoyaltyWithoutAnAccountIsNull(t *testing.T) {
	st := newEngagementStub(t, 200, `[]`)
	rr := callProducts(readyEngagementMux(st.srv.URL), "/api/me/loyalty", "user@example.com")
	if rr.Code != 200 || strings.TrimSpace(rr.Body.String()) != `{"account":null}` {
		t.Errorf("got %d %q", rr.Code, rr.Body.String())
	}
}

func TestEngagement_NeedsAVerifiedEmail(t *testing.T) {
	st := newEngagementStub(t, 200, `[]`)
	mux := readyEngagementMux(st.srv.URL)
	for _, p := range []string{"/api/me/notifications", "/api/me/loyalty"} {
		if rr := callProducts(mux, p, ""); rr.Code != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401", p, rr.Code)
		}
	}
	if len(st.got) != 0 {
		t.Errorf("upstream was called: %v", st.got)
	}
}

func TestEngagement_NoCustomerYetIsEmptyAndAsksNobody(t *testing.T) {
	cases := map[string]map[string][]byte{
		"no party":    {queryPartySearch: []byte(`[]`)},
		"no customer": {queryPartySearch: []byte(`[{"id":"party-1"}]`), queryCustomerSearch: []byte(`[]`)},
	}
	for name, replies := range cases {
		st := newEngagementStub(t, 200, `[{"id":"leak"}]`)
		mux := engagementMux(&MockRPCClient{CallRPCFunc: (&callRecorder{replies: replies}).handle}, st.srv.URL, stubTokens{token: "t"})

		if rr := callProducts(mux, "/api/me/notifications", "u@example.com"); rr.Code != 200 ||
			strings.TrimSpace(rr.Body.String()) != `{"notifications":[]}` || rr.Header().Get("X-Total-Count") != "0" {
			t.Errorf("%s notifications: %d %q", name, rr.Code, rr.Body.String())
		}
		if rr := callProducts(mux, "/api/me/loyalty", "u@example.com"); rr.Code != 200 || strings.TrimSpace(rr.Body.String()) != `{"account":null}` {
			t.Errorf("%s loyalty: %d %q", name, rr.Code, rr.Body.String())
		}
		if len(st.got) != 0 {
			t.Errorf("%s: upstream was called: %v", name, st.got)
		}
	}
}

func TestEngagement_ResolutionFailureIsNotForwarded(t *testing.T) {
	st := newEngagementStub(t, 200, `[]`)
	rpc := &MockRPCClient{CallRPCFunc: func(context.Context, string, string, any, map[string]any) ([]byte, error) {
		return nil, errors.New("broker down")
	}}
	mux := engagementMux(rpc, st.srv.URL, stubTokens{token: "t"})
	for _, p := range []string{"/api/me/notifications", "/api/me/loyalty"} {
		if rr := callProducts(mux, p, "u@example.com"); rr.Code != 500 {
			t.Errorf("%s: status = %d, want 500", p, rr.Code)
		}
	}
	if len(st.got) != 0 {
		t.Errorf("upstream was called: %v", st.got)
	}
}

func TestEngagement_UpstreamFailuresAreAGeneric502(t *testing.T) {
	for _, status := range []int{500, 401, 403, 404, 204} {
		st := newEngagementStub(t, status, `db password leaked`)
		for _, p := range []string{"/api/me/notifications", "/api/me/loyalty"} {
			rr := callProducts(readyEngagementMux(st.srv.URL), p, "u@example.com")
			if rr.Code != http.StatusBadGateway || strings.Contains(rr.Body.String(), "leaked") {
				t.Errorf("%s upstream %d: got %d %q", p, status, rr.Code, rr.Body.String())
			}
			var body rpcFailureBody
			if json.Unmarshal(rr.Body.Bytes(), &body) != nil || body.CorrelationID == "" {
				t.Errorf("%s upstream %d: body %q lacks a correlation id", p, status, rr.Body.String())
			}
		}
	}
}

func TestEngagement_BadPagingIs400(t *testing.T) {
	st := newEngagementStub(t, 400, `{"code":"badRequest"}`)
	rr := callProducts(readyEngagementMux(st.srv.URL), "/api/me/notifications?limit=0", "u@example.com")
	if rr.Code != 400 {
		t.Errorf("status = %d, want 400", rr.Code)
	}
}

func TestEngagement_ANonTMFReplyIs502(t *testing.T) {
	st := newEngagementStub(t, 200, `{"not":"an array"}`)
	for _, p := range []string{"/api/me/notifications", "/api/me/loyalty"} {
		if rr := callProducts(readyEngagementMux(st.srv.URL), p, "u@example.com"); rr.Code != 502 {
			t.Errorf("%s: status = %d, want 502", p, rr.Code)
		}
	}
}

func TestEngagement_UnreachableUnreadableAndUnbuildable(t *testing.T) {
	st := newEngagementStub(t, 200, `[]`)
	url := st.srv.URL
	st.srv.Close()
	if rr := callProducts(readyEngagementMux(url), "/api/me/loyalty", "u@example.com"); rr.Code != 502 {
		t.Errorf("closed upstream: %d, want 502", rr.Code)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "10")
		_, _ = w.Write([]byte("[]"))
	}))
	defer srv.Close()
	if rr := callProducts(readyEngagementMux(srv.URL), "/api/me/loyalty", "u@example.com"); rr.Code != 502 {
		t.Errorf("truncated body: %d, want 502", rr.Code)
	}
	if rr := callProducts(readyEngagementMux("http://bad host"), "/api/me/loyalty", "u@example.com"); rr.Code != 502 {
		t.Errorf("bad url: %d, want 502", rr.Code)
	}
}

func TestEngagement_NoTokenFailsClosedAndSendsNothing(t *testing.T) {
	st := newEngagementStub(t, 200, `[]`)
	rpc := &MockRPCClient{CallRPCFunc: readyCustomer().handle}
	for name, ts := range map[string]TokenSource{"none": nil, "idp down": stubTokens{err: errors.New("idp down")}} {
		mux := engagementMux(rpc, st.srv.URL, ts)
		if rr := callProducts(mux, "/api/me/notifications", "u@example.com"); rr.Code != 502 {
			t.Errorf("%s: status = %d, want 502", name, rr.Code)
		}
	}
	if len(st.got) != 0 {
		t.Errorf("upstream was called without a credential: %v", st.got)
	}
}

func TestEngagement_RoutesAreOffWithoutAnEngagementURL(t *testing.T) {
	mux := readyEngagementMux("")
	for _, p := range []string{"/api/me/notifications", "/api/me/loyalty"} {
		if rr := callProducts(mux, p, "u@example.com"); rr.Code != 404 {
			t.Errorf("%s: status = %d, want 404", p, rr.Code)
		}
	}
}

func TestHandler_EnableEngagementRegistersTheRoutes(t *testing.T) {
	st := newEngagementStub(t, 200, `[]`)
	h := NewHandler(&MockRPCClient{CallRPCFunc: readyCustomer().handle}, nil)
	h.EnableEngagement(st.srv.URL)
	h.SetEngagementTokenSource(stubTokens{token: "t"})
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	if rr := callProducts(mux, "/api/me/loyalty", "u@example.com"); rr.Code != 200 {
		t.Errorf("status = %d, want 200", rr.Code)
	}
}
