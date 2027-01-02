package apiauth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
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

// holdingIssuer answers the token endpoint only after release is closed, and counts the requests.
func holdingIssuer(t *testing.T) (ts *httptest.Server, calls *atomic.Int32, release func()) {
	t.Helper()
	calls = &atomic.Int32{}
	gate := make(chan struct{})
	var once sync.Once
	ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		<-gate
		_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":3600}`))
	}))
	release = func() { once.Do(func() { close(gate) }) }
	t.Cleanup(func() { release(); ts.Close() })
	return ts, calls, release
}

// Callers that find the cache stale together share one issuer request, and a slow issuer does
// not hold a lock: every caller gets the token and the issuer is asked exactly once.
func TestClientCredentialsConcurrentStaleCallersShareOneFetch(t *testing.T) {
	const callers = 20
	ts, calls, release := holdingIssuer(t)
	c := &ClientCredentials{TokenURL: ts.URL, ClientID: "bff"}

	var wg sync.WaitGroup
	tokens := make([]string, callers)
	errs := make([]error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tokens[i], errs[i] = c.Token(context.Background())
		}()
	}
	// Give every caller time to reach the held request; a caller that is late finds the token
	// cached, so the count is one either way, but an unshared fetch would show up as many.
	time.Sleep(100 * time.Millisecond)
	release()
	wg.Wait()
	for i := 0; i < callers; i++ {
		require.NoError(t, errs[i])
		assert.Equal(t, "tok", tokens[i])
	}
	assert.EqualValues(t, 1, calls.Load())

	tok, err := c.Token(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "tok", tok)
	assert.EqualValues(t, 1, calls.Load(), "the shared result is cached")
}

// A slow issuer never blocks a caller's own cancellation, and a caller that gives up does not
// take the shared fetch down with it.
func TestClientCredentialsCancelledCallersReturnAndDoNotFailOthers(t *testing.T) {
	ts, calls, release := holdingIssuer(t)
	c := &ClientCredentials{TokenURL: ts.URL, ClientID: "bff"}

	// The first caller starts the fetch and then cancels; it returns at once, issuer still held.
	first, cancelFirst := context.WithCancel(context.Background())
	firstErr := make(chan error, 1)
	go func() { _, err := c.Token(first); firstErr <- err }()
	require.Eventually(t, func() bool { return calls.Load() == 1 }, 5*time.Second, time.Millisecond)

	other := make(chan string, 1)
	otherErr := make(chan error, 1)
	go func() {
		tok, err := c.Token(context.Background())
		other <- tok
		otherErr <- err
	}()
	timed, cancelTimed := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelTimed()
	_, err := c.Token(timed)
	assert.ErrorIs(t, err, context.DeadlineExceeded)

	cancelFirst()
	assert.ErrorIs(t, <-firstErr, context.Canceled)

	release()
	require.NoError(t, <-otherErr)
	assert.Equal(t, "tok", <-other)
	assert.EqualValues(t, 1, calls.Load())
}

// A shared fetch is bounded even when no caller has a deadline.
func TestClientCredentialsSharedFetchIsBounded(t *testing.T) {
	old := fetchTimeout
	fetchTimeout = 50 * time.Millisecond
	t.Cleanup(func() { fetchTimeout = old })
	ts, _, _ := holdingIssuer(t)
	// No client timeout, so only fetchTimeout can end the request.
	c := &ClientCredentials{TokenURL: ts.URL, ClientID: "bff", Client: &http.Client{}}
	_, err := c.Token(context.Background())
	assert.ErrorContains(t, err, "token request")
}

// A failed shared fetch is returned to the callers that waited on it and the next call retries.
func TestClientCredentialsSharedFailureIsNotCached(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if fail.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":3600}`))
	}))
	t.Cleanup(ts.Close)
	c := &ClientCredentials{TokenURL: ts.URL, ClientID: "bff"}
	_, err := c.Token(context.Background())
	require.ErrorContains(t, err, "answered 502")
	fail.Store(false)
	tok, err := c.Token(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "tok", tok)
}

// A refresh replaces the cached token with the freshly fetched one (there is never more than one
// fetch in flight, so results cannot finish out of order).
func TestClientCredentialsRefreshReplacesTheCachedToken(t *testing.T) {
	var n atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if n.Add(1) == 1 {
			_, _ = w.Write([]byte(`{"access_token":"long","expires_in":7200}`))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"short","expires_in":60}`))
	}))
	t.Cleanup(ts.Close)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := &ClientCredentials{TokenURL: ts.URL, ClientID: "bff", now: func() time.Time { return now }}

	tok, err := c.Token(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "long", tok)
	now = now.Add(2 * time.Hour)
	tok, err = c.Token(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "short", tok)
	now = now.Add(time.Second)
	tok, err = c.Token(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "short", tok)
	// 60 s token with a 30 s margin: stale again after 31 s.
	assert.EqualValues(t, 2, n.Load())
}
