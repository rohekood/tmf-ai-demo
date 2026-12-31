package pricing_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/rating/internal/adapter/pricing"
	"tmf/services/rating/internal/core/domain"
)

type tokens struct {
	tok string
	err error
}

func (t tokens) Token(context.Context) (string, error) { return t.tok, t.err }

var query = domain.UsagePriceQuery{
	CustomerID: "cust-1", OfferingID: "off-1", UsageType: "data", Quantity: 1500,
	Date: time.Date(2026, 12, 30, 12, 0, 0, 0, time.FixedZone("x", 3600)),
}

func client(t *testing.T, h http.HandlerFunc, tok tokens) *pricing.Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := pricing.New(srv.URL+"/", tok, srv.Client())
	require.NoError(t, err)
	return c
}

func TestPriceUsage_SendsTheContractAndReadsTheAnswer(t *testing.T) {
	var gotAuth, gotPath, gotMethod string
	var gotBody map[string]any
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath, gotMethod = r.Header.Get("Authorization"), r.URL.Path, r.Method
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_, _ = io.WriteString(w, `{"currency":"EUR","netAmount":12.5,"taxAmount":2.5,"taxRate":0.2}`)
	}, tokens{tok: "tok-1"})

	a, err := c.PriceUsage(context.Background(), query)

	require.NoError(t, err)
	assert.Equal(t, "Bearer tok-1", gotAuth)
	assert.Equal(t, http.MethodPost, gotMethod)
	assert.Equal(t, pricing.Path, gotPath)
	assert.Equal(t, map[string]any{
		"customerId": "cust-1", "offeringId": "off-1", "usageType": "data", "quantity": float64(1500),
		"usageDate": "2026-12-30T11:00:00Z",
	}, gotBody)
	assert.Equal(t, "EUR", a.Currency)
	assert.Equal(t, "12.5", a.NetAmount.String())
	assert.Equal(t, "2.5", a.TaxAmount.String())
	assert.Equal(t, "0.2", a.TaxRate.String())
}

func TestPriceUsage_NoPriceIsNotAFailure(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, _ *http.Request) { http.NotFound(w, nil) }, tokens{tok: "t"})
	_, err := c.PriceUsage(context.Background(), query)
	assert.ErrorIs(t, err, domain.ErrNoUsagePrice)
	assert.NotErrorIs(t, err, domain.ErrPriceUnavailable)
}

func TestPriceUsage_EveryOtherFailureIsRetryable(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"server error": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
		"unauthorized": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) },
		"not json":     func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>") },
		"truncated": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			_, _ = io.WriteString(w, `{"cur`)
		},
	} {
		c := client(t, h, tokens{tok: "t"})
		_, err := c.PriceUsage(context.Background(), query)
		assert.ErrorIs(t, err, domain.ErrPriceUnavailable, name)
	}

	c := client(t, func(http.ResponseWriter, *http.Request) { t.Error("must not be called without a token") },
		tokens{err: errors.New("issuer down")})
	_, err := c.PriceUsage(context.Background(), query)
	assert.ErrorIs(t, err, domain.ErrPriceUnavailable, "no token")

	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	dead, err := pricing.New(url, tokens{tok: "t"}, nil)
	require.NoError(t, err)
	_, err = dead.PriceUsage(context.Background(), query)
	assert.ErrorIs(t, err, domain.ErrPriceUnavailable, "unreachable")
}

func TestNew_RefusesAUrlThatIsNotAbsoluteHTTP(t *testing.T) {
	for _, u := range []string{"", "pricing:8080", "ftp://pricing", "http://", "://x"} {
		_, err := pricing.New(u, tokens{}, nil)
		assert.Error(t, err, u)
	}
}
