package tokenrefresh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"tmf/pkg/apiauth"
)

type counting struct {
	n   *atomic.Int32
	err error
}

func (c counting) Token(context.Context) (string, error) {
	if c.err != nil {
		return "", c.err
	}
	return "tok-" + string(rune('0'+c.n.Add(1))), nil
}

// caching fetches its token once, like apiauth.ClientCredentials, and counts the fetches.
type caching struct {
	n    *atomic.Int32
	once sync.Once
	tok  string
}

func (c *caching) Token(context.Context) (string, error) {
	c.once.Do(func() { c.tok = "tok-" + string(rune('0'+c.n.Add(1))) })
	return c.tok, nil
}

type plain struct{}

func (plain) Token(context.Context) (string, error) { return "plain", nil }

func builder(url string) func(string) (*http.Request, error) {
	return func(tok string) (*http.Request, error) {
		req, err := http.NewRequest(http.MethodPost, url, strings.NewReader("body"))
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		return req, err
	}
}

func TestRenewing_InvalidateMakesTheNextTokenANewOne(t *testing.T) {
	var made atomic.Int32
	r := New(func() Source { return counting{n: &made} })
	a, h, err := r.TokenFor(context.Background())
	require.NoError(t, err)

	r.Invalidate(h)
	b, err := r.Token(context.Background())

	require.NoError(t, err)
	assert.Equal(t, "tok-1", a)
	assert.Equal(t, "tok-2", b)
}

func TestDo_A401DropsTheTokenAndRetriesOnceWithANewOneAndTheSameBody(t *testing.T) {
	var seen []string
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seen, bodies = append(seen, r.Header.Get("Authorization")), append(bodies, string(b))
		if len(seen) == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	var made atomic.Int32
	r := New(func() Source { return counting{n: &made} })

	resp, err := Do(context.Background(), srv.Client(), r, "x", builder(srv.URL))

	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, []string{"Bearer tok-1", "Bearer tok-2"}, seen)
	assert.Equal(t, []string{"body", "body"}, bodies)
}

func TestDo_ASecond401IsReturnedAndNotRetriedAgain(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	var made atomic.Int32

	resp, err := Do(context.Background(), srv.Client(), New(func() Source { return counting{n: &made} }), "x", builder(srv.URL))

	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.EqualValues(t, 2, calls.Load())
}

func TestDo_ASourceThatCannotBeInvalidatedGetsTheFirst401(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	resp, err := Do(context.Background(), srv.Client(), plain{}, "x", builder(srv.URL))

	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.EqualValues(t, 1, calls.Load())
}

func TestDo_OtherAnswersAreNotRetried(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	var made atomic.Int32

	resp, err := Do(context.Background(), srv.Client(), New(func() Source { return counting{n: &made} }), "x", builder(srv.URL))

	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.EqualValues(t, 1, calls.Load())
}

func TestDo_Failures(t *testing.T) {
	t.Run("no token", func(t *testing.T) {
		_, err := Do(context.Background(), http.DefaultClient, counting{err: errors.New("issuer down")}, "rating", builder("http://x"))
		assert.ErrorContains(t, err, "no token for rating: issuer down")
	})
	t.Run("request not built", func(t *testing.T) {
		_, err := Do(context.Background(), http.DefaultClient, plain{}, "x", builder("http://bad host/"))
		assert.Error(t, err)
	})
	t.Run("request fails", func(t *testing.T) {
		_, err := Do(context.Background(), http.DefaultClient, plain{}, "x", builder("http://127.0.0.1:1/"))
		assert.Error(t, err)
	})
	t.Run("no token on the retry", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
		defer srv.Close()
		var made atomic.Int32
		first := true
		r := New(func() Source {
			if first {
				first = false
				return counting{n: &made}
			}
			return counting{err: errors.New("revoked client")}
		})
		_, err := Do(context.Background(), srv.Client(), r, "x", builder(srv.URL))
		assert.ErrorContains(t, err, "revoked client")
	})
}

func TestRenewing_ABurstOf401sForOneTokenRefreshesOnce(t *testing.T) {
	var made atomic.Int32
	r := New(func() Source { return &caching{n: &made} })
	_, h, err := r.TokenFor(context.Background())
	require.NoError(t, err)
	const n = 50
	toks := make([]string, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.Invalidate(h) // each of the n requests got a 401 for the same token
			toks[i], _ = r.Token(context.Background())
		}()
	}
	wg.Wait()

	assert.EqualValues(t, 2, made.Load(), "one token at the start, one refresh for the whole burst")
	for _, tok := range toks {
		assert.Equal(t, "tok-2", tok)
	}
}

func TestRenewing_ALate401ForAnOldTokenKeepsTheTokenAlreadyRenewed(t *testing.T) {
	var made atomic.Int32
	r := New(func() Source { return &caching{n: &made} })
	_, old, err := r.TokenFor(context.Background())
	require.NoError(t, err)
	r.Invalidate(old)
	renewed, err := r.Token(context.Background())
	require.NoError(t, err)

	r.Invalidate(old) // the late 401, answered for the token before the refresh
	after, err := r.Token(context.Background())

	require.NoError(t, err)
	assert.Equal(t, renewed, after)
	assert.EqualValues(t, 2, made.Load())
}

// A burst of requests that all get a 401 for the same token, released together, through Do over the
// real apiauth.ClientCredentials (the lock that makes the refresh one fetch) and a token issuer
// that counts its requests: the issuer sees the first token and one refresh, whatever the burst.
func TestDo_ABurstOf401sForOneTokenCostsTheIssuerOneRefreshWithTheRealClientCredentials(t *testing.T) {
	const n = 50
	var issued atomic.Int32
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": fmt.Sprintf("tok-%d", issued.Add(1)), "expires_in": 3600})
	}))
	defer issuer.Close()

	var arrived atomic.Int32
	allArrived := make(chan struct{})
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer tok-1" {
			w.WriteHeader(http.StatusOK)
			return
		}
		// answer no 401 until every request of the burst holds the first token
		if arrived.Add(1) == n {
			close(allArrived)
		}
		select {
		case <-allArrived:
		case <-time.After(30 * time.Second): // a token source that hands out other tokens: fail, not hang
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer api.Close()

	cred := &apiauth.ClientCredentials{TokenURL: issuer.URL, ClientID: "billing", Client: issuer.Client()}
	r := New(func() Source {
		return &apiauth.ClientCredentials{TokenURL: cred.TokenURL, ClientID: cred.ClientID, Client: cred.Client}
	})
	start := make(chan struct{})
	statuses := make([]int, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			resp, err := Do(context.Background(), api.Client(), r, "x", builder(api.URL))
			if err == nil {
				statuses[i] = resp.StatusCode
				_ = resp.Body.Close()
			}
		}()
	}
	close(start)
	wg.Wait()

	assert.EqualValues(t, 2, issued.Load(), "one token at the start, one refresh for the whole burst")
	assert.EqualValues(t, 2*n, calls.Load(), "every request is sent twice: refused, then with the new token")
	for _, s := range statuses {
		assert.Equal(t, http.StatusOK, s)
	}
}
