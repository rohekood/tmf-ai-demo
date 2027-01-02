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
	"time"
)

type recommendationStub struct {
	status int
	body   string
	got    []string
	bodies []string
	srv    *httptest.Server
}

func newRecommendationStub(t *testing.T, status int, body string) *recommendationStub {
	t.Helper()
	s := &recommendationStub{status: status, body: body}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.got = append(s.got, r.Method+" "+r.URL.RequestURI())
		s.bodies = append(s.bodies, string(b))
		if r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("content type = %q", r.Header.Get("Content-Type"))
		}
		w.WriteHeader(s.status)
		_, _ = w.Write([]byte(s.body))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func recommendationMux(rec *callRecorder, baseURL string) *http.ServeMux {
	h := NewRecommendationHandler(&MockRPCClient{CallRPCFunc: rec.handle})
	h.Enable(baseURL)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	return mux
}

func callRecommendations(mux *http.ServeMux, email string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", "/api/me/recommendations?relatedParty.id=victim&customerId=victim", nil)
	if email != "" {
		req = withEmail(req, email)
	}
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	return rr
}

const recommendationReply = `{"id":"q1","@type":"QueryProductRecommendation","relatedParty":[{"id":"cust-1"}],"recommendationItem":[
 {"id":"1","@type":"ProductRecommendationItem","priority":1,"productOffering":{"id":"o-1","name":"Fibre 1000"},"recommendationType":"upsell","reasonCode":"faster","reason":"You could go faster.","recurringPrice":{"value":49.9,"unit":"EUR"}},
 {"id":"2","@type":"ProductRecommendationItem","priority":2,"productOffering":{"id":"o-2","name":"Mesh"},"recommendationType":"crosssell","reasonCode":"has-broadband","reason":"Cover the whole home."}]}`

type recommendationsBody struct {
	Recommendations []recommendationJSON `json:"recommendations"`
}

func TestRecommendations_AreForTheVerifiedCustomerOnly(t *testing.T) {
	stub := newRecommendationStub(t, 200, recommendationReply)
	rr := callRecommendations(recommendationMux(readyCustomer(), stub.srv.URL), "user@example.com")

	if rr.Code != 200 {
		t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
	}
	var got recommendationsBody
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Recommendations) != 2 || got.Recommendations[0].ProductOffering.ID != "o-1" ||
		got.Recommendations[0].RecommendationType != "upsell" || got.Recommendations[0].Reason != "You could go faster." ||
		got.Recommendations[0].RecurringPrice == nil || got.Recommendations[0].RecurringPrice.Value != 49.9 ||
		got.Recommendations[1].RecurringPrice != nil || got.Recommendations[1].ProductOffering.Name != "Mesh" {
		t.Errorf("recommendations = %+v", got.Recommendations)
	}
	wantPath := "POST /tmf-api/recommendationManagement/v4/queryProductRecommendation"
	if len(stub.got) != 1 || stub.got[0] != wantPath {
		t.Errorf("upstream = %v, want %s", stub.got, wantPath)
	}
	// The customer comes from the session: nothing the caller sent reaches the service.
	if stub.bodies[0] != `{"relatedParty":[{"id":"cust-1","role":"customer"}]}` || strings.Contains(stub.bodies[0], "victim") {
		t.Errorf("upstream body = %s", stub.bodies[0])
	}
}

func TestRecommendations_EmptyReplyIsAnEmptyList(t *testing.T) {
	for _, body := range []string{`{"recommendationItem":[]}`, `{}`} {
		stub := newRecommendationStub(t, 201, body)
		rr := callRecommendations(recommendationMux(readyCustomer(), stub.srv.URL), "user@example.com")
		if rr.Code != 200 || strings.TrimSpace(rr.Body.String()) != `{"recommendations":[]}` {
			t.Errorf("%s: got %d %q", body, rr.Code, rr.Body.String())
		}
	}
}

func TestRecommendations_NeedsAVerifiedEmail(t *testing.T) {
	stub := newRecommendationStub(t, 200, recommendationReply)
	rr := callRecommendations(recommendationMux(readyCustomer(), stub.srv.URL), "")
	if rr.Code != http.StatusUnauthorized || len(stub.got) != 0 {
		t.Errorf("status = %d, upstream = %v", rr.Code, stub.got)
	}
}

func TestRecommendations_NoCustomerYetIsEmptyAndAsksNobody(t *testing.T) {
	cases := map[string]map[string][]byte{
		"no party":    {queryPartySearch: []byte(`[]`)},
		"no customer": {queryPartySearch: []byte(`[{"id":"party-1"}]`), queryCustomerSearch: []byte(`[]`)},
	}
	for name, replies := range cases {
		stub := newRecommendationStub(t, 200, recommendationReply)
		rr := callRecommendations(recommendationMux(&callRecorder{replies: replies}, stub.srv.URL), "u@example.com")
		if rr.Code != 200 || strings.TrimSpace(rr.Body.String()) != `{"recommendations":[]}` || len(stub.got) != 0 {
			t.Errorf("%s: %d %q upstream=%v", name, rr.Code, rr.Body.String(), stub.got)
		}
	}
}

func TestRecommendations_ResolutionFailureIsAnError(t *testing.T) {
	stub := newRecommendationStub(t, 200, recommendationReply)
	h := NewRecommendationHandler(&MockRPCClient{CallRPCFunc: func(context.Context, string, string, any, map[string]any) ([]byte, error) {
		return nil, errors.New("broker down")
	}})
	h.Enable(stub.srv.URL)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	if rr := callRecommendations(mux, "u@example.com"); rr.Code != 500 || len(stub.got) != 0 {
		t.Errorf("status = %d, upstream = %v", rr.Code, stub.got)
	}
}

func TestRecommendations_UpstreamTroubleDegradesToNone(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"502":            {502, `{"code":"502"}`},
		"404":            {404, `{"code":"404"}`},
		"500":            {500, `db password leaked`},
		"not json":       {200, `<html>`},
		"wrong shape":    {200, `{"recommendationItem":"x"}`},
		"unauthorised":   {401, ``},
		"no content":     {204, ``},
		"partial object": {200, `{"recommendationItem":[{"priority":"high"}]}`},
	} {
		stub := newRecommendationStub(t, tc.status, tc.body)
		rr := callRecommendations(recommendationMux(readyCustomer(), stub.srv.URL), "u@example.com")
		if rr.Code != 200 || strings.TrimSpace(rr.Body.String()) != `{"recommendations":[]}` {
			t.Errorf("%s: got %d %q", name, rr.Code, rr.Body.String())
		}
	}
}

func TestRecommendations_UnreachableServiceDegradesToNone(t *testing.T) {
	stub := newRecommendationStub(t, 200, recommendationReply)
	url := stub.srv.URL
	stub.srv.Close()
	rr := callRecommendations(recommendationMux(readyCustomer(), url), "u@example.com")
	if rr.Code != 200 || strings.TrimSpace(rr.Body.String()) != `{"recommendations":[]}` {
		t.Errorf("got %d %q", rr.Code, rr.Body.String())
	}
}

func TestRecommendations_SlowServiceTimesOutToNone(t *testing.T) {
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-done }))
	t.Cleanup(func() { close(done); srv.Close() })
	h := NewRecommendationHandler(&MockRPCClient{CallRPCFunc: readyCustomer().handle})
	h.Enable(srv.URL)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	start := time.Now()
	rr := callRecommendations(mux, "u@example.com")
	if rr.Code != 200 || strings.TrimSpace(rr.Body.String()) != `{"recommendations":[]}` {
		t.Errorf("got %d %q", rr.Code, rr.Body.String())
	}
	if d := time.Since(start); d > recommendationTimeout+2*time.Second {
		t.Errorf("took %v, want about %v", d, recommendationTimeout)
	}
}

func TestRecommendations_BadBaseURLDegradesToNone(t *testing.T) {
	rr := callRecommendations(recommendationMux(readyCustomer(), "http://bad host"), "u@example.com")
	if rr.Code != 200 || strings.TrimSpace(rr.Body.String()) != `{"recommendations":[]}` {
		t.Errorf("got %d %q", rr.Code, rr.Body.String())
	}
}

func TestRecommendations_OffWithoutAURL(t *testing.T) {
	if rr := callRecommendations(recommendationMux(readyCustomer(), ""), "u@example.com"); rr.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rr.Code)
	}
}

func TestHandler_EnableRecommendationRegistersTheRoute(t *testing.T) {
	stub := newRecommendationStub(t, 200, recommendationReply)
	h := NewHandler(&MockRPCClient{CallRPCFunc: readyCustomer().handle}, nil)
	h.EnableRecommendation(stub.srv.URL)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	if rr := callRecommendations(mux, "u@example.com"); rr.Code != 200 || !strings.Contains(rr.Body.String(), "o-1") {
		t.Errorf("got %d %q", rr.Code, rr.Body.String())
	}
}
