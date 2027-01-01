package ranker_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/recommendation/internal/adapter/ranker"
	"tmf/services/recommendation/internal/core/domain"
)

var req = domain.RankRequest{Tier: "Standard", Candidates: []domain.RankCandidate{
	{ID: "b", Price: 10, Currency: "EUR"}, {ID: "a", Price: 30, Currency: "EUR"},
	{ID: "c", Price: 30, Currency: "EUR"}, {ID: "u", Price: 99, Currency: "USD"},
}}

func TestRuleOrderKeepsTheOrder(t *testing.T) {
	got, err := ranker.RuleOrder{}.Rank(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, []string{"b", "a", "c", "u"}, got)
}

func TestMockIsDearestFirstPerCurrency(t *testing.T) {
	got, err := ranker.Mock{}.Rank(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "c", "b", "u"}, got)
	assert.Equal(t, "b", req.Candidates[0].ID, "the request is not mutated")
}

func provider(t *testing.T, h http.HandlerFunc) *ranker.HTTP {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return ranker.NewHTTP(srv.URL, "k-1", srv.Client())
}

func TestHTTPSendsOnlyTheRequestAndReadsTheRanking(t *testing.T) {
	var body map[string]any
	var auth string
	h := provider(t, func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		assert.Equal(t, http.MethodPost, r.Method)
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		_, _ = w.Write([]byte(`{"ranking":["a","b"]}`))
	})
	got, err := h.Rank(context.Background(), domain.RankRequest{Tier: "VIP", Candidates: []domain.RankCandidate{{ID: "a", Categories: []string{"Fiber"}}, {ID: "b"}}})
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b"}, got)
	assert.Equal(t, "Bearer k-1", auth)
	assert.ElementsMatch(t, []string{"tier", "heldCategories", "candidates"}, keys(body))
	assert.Equal(t, []any{}, body["heldCategories"], "an empty list, not null")
}

func keys(m map[string]any) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestHTTPWithoutKeySendsNoAuthorization(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{"ranking":[]}`))
	}))
	defer srv.Close()
	got, err := ranker.NewHTTP(srv.URL, "", srv.Client()).Rank(context.Background(), req)
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestHTTPFailures(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"status":     func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) },
		"not json":   func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`nope`)) },
		"no ranking": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) },
	}
	for name, fn := range cases {
		_, err := provider(t, fn).Rank(context.Background(), req)
		assert.Error(t, err, name)
	}

	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	_, err := ranker.NewHTTP(url, "", http.DefaultClient).Rank(context.Background(), req)
	assert.Error(t, err, "unreachable provider")

	_, err = ranker.NewHTTP("://bad", "", http.DefaultClient).Rank(context.Background(), req)
	assert.Error(t, err, "bad url")

	bad := domain.RankRequest{Candidates: []domain.RankCandidate{{ID: "x", Price: nan()}}}
	_, err = ranker.NewHTTP(url, "", http.DefaultClient).Rank(context.Background(), bad)
	assert.Error(t, err, "unencodable request")
}

func nan() float64 { z := 0.0; return z / z }

func TestHTTPNon200AnswerLeavesTheConnectionReusable(t *testing.T) {
	var conns atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write(bytes.Repeat([]byte("x"), 64<<10)) // larger than what the client reads on its own
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	h := ranker.NewHTTP(srv.URL, "", &http.Client{Transport: tr})
	for range 3 {
		_, err := h.Rank(context.Background(), req)
		require.Error(t, err)
	}
	assert.EqualValues(t, 1, conns.Load(), "the error body is drained so one connection serves every call")
}
