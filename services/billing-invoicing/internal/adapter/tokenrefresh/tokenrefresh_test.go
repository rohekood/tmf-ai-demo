package tokenrefresh

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	a, err := r.Token(context.Background())
	require.NoError(t, err)

	r.Invalidate()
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
