package apiauth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tokenServer answers the token endpoint with status and body and records the last form.
func tokenServer(t *testing.T, status int, body string) (*httptest.Server, *atomic.Int32, *atomic.Value) {
	t.Helper()
	calls, form := &atomic.Int32{}, &atomic.Value{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_ = r.ParseForm()
		form.Store(r.PostForm)
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "application/x-www-form-urlencoded", r.Header.Get("Content-Type"))
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(ts.Close)
	return ts, calls, form
}

func TestClientCredentialsFetchesAndCaches(t *testing.T) {
	ts, calls, form := tokenServer(t, 200, `{"access_token":"tok-1","expires_in":3600}`)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := &ClientCredentials{TokenURL: ts.URL, ClientID: "bff", ClientSecret: "s3cret", Audience: "api", Scope: "order:read:any", now: func() time.Time { return now }}

	tok, err := c.Token(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "tok-1", tok)
	f := form.Load().(url.Values)
	assert.Equal(t, []string{"client_credentials"}, f["grant_type"])
	assert.Equal(t, []string{"bff"}, f["client_id"])
	assert.Equal(t, []string{"s3cret"}, f["client_secret"])
	assert.Equal(t, []string{"api"}, f["audience"])
	assert.Equal(t, []string{"order:read:any"}, f["scope"])

	// Cached while it has more than the refresh margin left.
	now = now.Add(time.Hour - time.Minute)
	_, err = c.Token(context.Background())
	require.NoError(t, err)
	assert.EqualValues(t, 1, calls.Load())

	// Replaced shortly before it expires.
	now = now.Add(31 * time.Second)
	_, err = c.Token(context.Background())
	require.NoError(t, err)
	assert.EqualValues(t, 2, calls.Load())
}

func TestClientCredentialsOptionalFieldsAreOmitted(t *testing.T) {
	ts, _, form := tokenServer(t, 200, `{"access_token":"t","expires_in":60}`)
	c := &ClientCredentials{TokenURL: ts.URL, ClientID: "bff"} // default clock and client
	_, err := c.Token(context.Background())
	require.NoError(t, err)
	f := form.Load().(url.Values)
	for _, k := range []string{"client_secret", "audience", "scope"} {
		assert.NotContains(t, f, k)
	}
}

func TestClientCredentialsFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
		want   string
	}{
		"status":     {500, `{}`, "answered 500"},
		"not json":   {200, `nope`, "token response"},
		"no token":   {200, `{"expires_in":60}`, "no access_token"},
		"no expiry":  {200, `{"access_token":"t"}`, "no access_token or expires_in"},
		"bad expiry": {200, `{"access_token":"t","expires_in":-1}`, "no access_token or expires_in"},
	} {
		t.Run(name, func(t *testing.T) {
			ts, _, _ := tokenServer(t, tc.status, tc.body)
			c := &ClientCredentials{TokenURL: ts.URL, ClientID: "bff"}
			tok, err := c.Token(context.Background())
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Empty(t, tok)
		})
	}
	t.Run("unreachable", func(t *testing.T) {
		ts, _, _ := tokenServer(t, 200, `{}`)
		url := ts.URL
		ts.Close()
		_, err := (&ClientCredentials{TokenURL: url, ClientID: "bff"}).Token(context.Background())
		assert.ErrorContains(t, err, "token request")
	})
	t.Run("bad url", func(t *testing.T) {
		_, err := (&ClientCredentials{TokenURL: "http://[::1", ClientID: "bff"}).Token(context.Background())
		assert.ErrorContains(t, err, "token request")
	})
	t.Run("truncated body", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write([]byte(`{"acc`))
		}))
		defer ts.Close()
		_, err := (&ClientCredentials{TokenURL: ts.URL, ClientID: "bff"}).Token(context.Background())
		assert.ErrorContains(t, err, "token response")
	})
	t.Run("failure is not cached", func(t *testing.T) {
		ok := false
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if !ok {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "t", "expires_in": 60})
		}))
		defer ts.Close()
		c := &ClientCredentials{TokenURL: ts.URL, ClientID: "bff"}
		_, err := c.Token(context.Background())
		require.Error(t, err)
		ok = true
		tok, err := c.Token(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "t", tok)
	})
}
