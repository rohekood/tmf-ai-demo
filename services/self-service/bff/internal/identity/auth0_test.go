package identity

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

type fixedToken struct {
	tok string
	err error
}

func (f fixedToken) Token(context.Context) (string, error) { return f.tok, f.err }

type recordedReq struct {
	method, path, rawPath, query, auth, ctype, body string
}

// fakeAuth0 records Management API requests and answers from a script.
type fakeAuth0 struct {
	mu     sync.Mutex
	reqs   []recordedReq
	status int    // answer status (default 200)
	search string // body for GET /users
}

func (f *fakeAuth0) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.reqs = append(f.reqs, recordedReq{r.Method, r.URL.Path, r.URL.EscapedPath(), r.URL.RawQuery, r.Header.Get("Authorization"), r.Header.Get("Content-Type"), string(b)})
	f.mu.Unlock()
	if f.status != 0 {
		w.WriteHeader(f.status)
		_, _ = w.Write([]byte(`{"email":"secret@example.com"}`))
		return
	}
	if r.Method == http.MethodGet {
		_, _ = w.Write([]byte(f.search))
		return
	}
	_, _ = w.Write([]byte(`{}`))
}

func newTestAuth0(t *testing.T, f *fakeAuth0, tok TokenSource) *Auth0 {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return newAuth0(srv.URL+"/api/v2", tok, srv.Client())
}

func appMetadata(t *testing.T, body string) map[string]any {
	t.Helper()
	var out struct {
		AppMetadata map[string]any `json:"app_metadata"`
		UserMeta    any            `json:"user_metadata"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	if out.UserMeta != nil {
		t.Error("user_metadata must never be written")
	}
	return out.AppMetadata
}

func TestAuth0_SetCustomerID(t *testing.T) {
	f := &fakeAuth0{}
	a := newTestAuth0(t, f, fixedToken{tok: "tok"})
	if err := a.SetCustomerID(context.Background(), "auth0|abc", cust); err != nil {
		t.Fatal(err)
	}
	r := f.reqs[0]
	if r.method != "PATCH" || r.path != "/api/v2/users/auth0|abc" || r.rawPath != "/api/v2/users/auth0%7Cabc" {
		t.Errorf("request = %+v", r)
	}
	if r.auth != "Bearer tok" || r.ctype != "application/json" {
		t.Errorf("headers = %+v", r)
	}
	meta := appMetadata(t, r.body)
	if v, has := meta[MetaCustomerErased]; !has || v != nil || meta[MetaCustomerID] != cust {
		t.Errorf("app_metadata = %v, want customer_id set and customer_erased null", meta)
	}
}

func TestAuth0_ClearCustomerID(t *testing.T) {
	f := &fakeAuth0{search: `[{"user_id":"auth0|a"},{"user_id":""},{"user_id":"google-oauth2|b"}]`}
	a := newTestAuth0(t, f, fixedToken{tok: "tok"})
	if err := a.ClearCustomerID(context.Background(), strings.ToUpper(cust)); err != nil {
		t.Fatal(err)
	}
	if len(f.reqs) != 3 {
		t.Fatalf("requests = %+v", f.reqs)
	}
	q, _ := url.ParseQuery(f.reqs[0].query)
	if f.reqs[0].method != "GET" || f.reqs[0].path != "/api/v2/users" || q.Get("q") != `app_metadata.customer_id:"`+cust+`"` ||
		q.Get("search_engine") != "v3" || q.Get("fields") != "user_id" {
		t.Errorf("search = %+v", f.reqs[0])
	}
	for i, id := range []string{"auth0%7Ca", "google-oauth2%7Cb"} {
		r := f.reqs[i+1]
		meta := appMetadata(t, r.body)
		if r.method != "PATCH" || r.rawPath != "/api/v2/users/"+id || meta[MetaCustomerErased] != true {
			t.Errorf("patch %d = %+v", i, r)
		}
		if v, has := meta[MetaCustomerID]; !has || v != nil {
			t.Errorf("customer_id must be null (removed): %v", meta)
		}
	}
}

func TestAuth0_ClearCustomerID_NoUsersIsNotAnError(t *testing.T) {
	f := &fakeAuth0{search: `[]`}
	a := newTestAuth0(t, f, fixedToken{tok: "t"})
	if err := a.ClearCustomerID(context.Background(), cust); err != nil || len(f.reqs) != 1 {
		t.Errorf("err = %v, requests = %d", err, len(f.reqs))
	}
}

func TestAuth0_Errors(t *testing.T) {
	ctx := context.Background()
	t.Run("blank ids", func(t *testing.T) {
		a := newTestAuth0(t, &fakeAuth0{}, fixedToken{tok: "t"})
		if a.SetCustomerID(ctx, "", cust) == nil || a.SetCustomerID(ctx, "u", "") == nil || a.ClearCustomerID(ctx, "") == nil {
			t.Error("blank ids must be refused")
		}
	})
	t.Run("token failure", func(t *testing.T) {
		a := newTestAuth0(t, &fakeAuth0{}, fixedToken{err: errors.New("no token")})
		if err := a.SetCustomerID(ctx, "u", cust); err == nil || !strings.Contains(err.Error(), "no token") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("status is reported without the body", func(t *testing.T) {
		a := newTestAuth0(t, &fakeAuth0{status: 429}, fixedToken{tok: "t"})
		err := a.SetCustomerID(ctx, "u", cust)
		if err == nil || !strings.Contains(err.Error(), "429") || strings.Contains(err.Error(), "secret@example.com") {
			t.Errorf("err = %v", err)
		}
		if err := a.ClearCustomerID(ctx, cust); err == nil {
			t.Error("search failure must be an error")
		}
	})
	t.Run("search reply is not JSON", func(t *testing.T) {
		a := newTestAuth0(t, &fakeAuth0{search: `nope`}, fixedToken{tok: "t"})
		if err := a.ClearCustomerID(ctx, cust); err == nil {
			t.Error("want an error")
		}
	})
	t.Run("patch failure while clearing", func(t *testing.T) {
		calls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`[{"user_id":"auth0|a"}]`))
				return
			}
			w.WriteHeader(500)
		}))
		defer srv.Close()
		a := newAuth0(srv.URL, fixedToken{tok: "t"}, srv.Client())
		if err := a.ClearCustomerID(ctx, cust); err == nil || calls != 2 {
			t.Errorf("err = %v calls = %d", err, calls)
		}
	})
	t.Run("unreachable server", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		base := srv.URL
		srv.Close()
		a := newAuth0(base, fixedToken{tok: "t"}, http.DefaultClient)
		if err := a.SetCustomerID(ctx, "u", cust); err == nil {
			t.Error("want a connection error")
		}
	})
	t.Run("bad base URL", func(t *testing.T) {
		a := newAuth0("http://bad host", fixedToken{tok: "t"}, http.DefaultClient)
		if err := a.SetCustomerID(ctx, "u", cust); err == nil {
			t.Error("want a request error")
		}
	})
	t.Run("body read failure", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "10")
			_, _ = w.Write([]byte("abc"))
		}))
		defer srv.Close()
		a := newAuth0(srv.URL, fixedToken{tok: "t"}, srv.Client())
		if err := a.SetCustomerID(ctx, "u", cust); err == nil {
			t.Error("want a read error")
		}
	})
}

func TestMetaCustomerIDQuery_EscapesTheID(t *testing.T) {
	got := MetaCustomerIDQuery(`a"b\c OR app_metadata.x:*`)
	want := `app_metadata.customer_id:"a\"b\\c OR app_metadata.x:*"`
	if got != want {
		t.Errorf("query = %s, want %s", got, want)
	}
}

func TestNewAuth0_BuildsManagementURLsFromTheDomain(t *testing.T) {
	for _, d := range []string{"t.eu.auth0.com", "https://t.eu.auth0.com/"} {
		a := NewAuth0(d, "id", "secret")
		if a.baseURL != "https://t.eu.auth0.com/api/v2" || a.tokens == nil || a.client == nil {
			t.Errorf("NewAuth0(%q) = %+v", d, a)
		}
	}
}
