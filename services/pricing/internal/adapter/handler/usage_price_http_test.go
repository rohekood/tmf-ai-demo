package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/apiauth"
	"tmf/pkg/apiauth/apiauthtest"
	"tmf/services/pricing/internal/adapter/handler"
	"tmf/services/pricing/internal/core/domain"
	"tmf/services/pricing/internal/core/ports"
	"tmf/services/pricing/internal/usecase"
)

// stubUsage answers every question with a fixed result and records the query.
type stubUsage struct {
	quote domain.UsageQuote
	err   error
	got   *domain.UsageQuery
	calls int
}

func (s *stubUsage) QuoteUsage(_ context.Context, q domain.UsageQuery) (domain.UsageQuote, error) {
	s.calls++
	s.got = &q
	return s.quote, s.err
}

func usageServer(t *testing.T, uc ports.UsagePriceUseCase) (*apiauthtest.Issuer, http.Handler) {
	t.Helper()
	issuer := apiauthtest.New(t)
	authn, err := apiauth.New(issuer.Config())
	require.NoError(t, err)
	mux := http.NewServeMux()
	handler.NewUsagePriceAPI(uc, authn).Register(mux)
	return issuer, mux
}

func post(h http.Handler, tok, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, handler.UsagePricePath, strings.NewReader(body))
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func serviceToken(i *apiauthtest.Issuer, scopes ...string) string {
	return i.Token(apiauthtest.Claims{Sub: "rating-client", Scopes: scopes})
}

const goodBody = `{"customerId":"22222222-2222-4222-8222-222222222222","offeringId":"11111111-1111-4111-8111-111111111111","usageType":"data","quantity":1500,"usageDate":"2026-12-30T12:00:00+01:00"}`

func TestUsagePrice_AnswersTheQuoteForTheWholeQuantity(t *testing.T) {
	uc := &stubUsage{quote: domain.UsageQuote{Currency: "EUR", NetAmount: "12.50", TaxAmount: "3.00", TaxRate: "0.24"}}
	issuer, h := usageServer(t, uc)

	rec := post(h, serviceToken(issuer, handler.ScopeUsagePrice), goodBody)

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	assert.JSONEq(t, `{"currency":"EUR","netAmount":12.50,"taxAmount":3.00,"taxRate":0.24}`, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"netAmount":12.50`, "two decimals are kept: no float formatting")
	assert.Equal(t, domain.UsageQuery{
		CustomerID: "22222222-2222-4222-8222-222222222222", OfferingID: "11111111-1111-4111-8111-111111111111",
		UsageType: "data", Quantity: 1500, Date: time.Date(2026, 12, 30, 11, 0, 0, 0, time.UTC),
	}, domain.UsageQuery{CustomerID: uc.got.CustomerID, OfferingID: uc.got.OfferingID, UsageType: uc.got.UsageType, Quantity: uc.got.Quantity, Date: uc.got.Date.UTC()})
}

func TestUsagePrice_RefusesWithoutAValidTokenOrTheScope(t *testing.T) {
	uc := &stubUsage{}
	issuer, h := usageServer(t, uc)

	for _, tok := range []string{"", "forged", apiauthtest.Tamper(serviceToken(issuer, handler.ScopeUsagePrice))} {
		assert.Equal(t, http.StatusUnauthorized, post(h, tok, goodBody).Code, tok)
	}
	for name, tok := range map[string]string{
		"no scope":      serviceToken(issuer),
		"other scope":   serviceToken(issuer, "usage:write"),
		"customer":      issuer.Token(apiauthtest.Claims{Sub: "auth0|c", Customer: "c", Scopes: []string{"cart:write"}}),
		"similar scope": serviceToken(issuer, "usage:price:any"),
	} {
		// A body that would be a 400 must not matter: the scope is checked first.
		rec := post(h, tok, `{`)
		require.Equal(t, http.StatusForbidden, rec.Code, name)
		assert.Contains(t, rec.Header().Get("WWW-Authenticate"), "insufficient_scope")
	}
	assert.Zero(t, uc.calls, "the use case was never called")
}

func TestUsagePrice_OnlyPostIsServed(t *testing.T) {
	issuer, h := usageServer(t, &stubUsage{})
	req := httptest.NewRequest(http.MethodGet, handler.UsagePricePath, nil)
	req.Header.Set("Authorization", "Bearer "+serviceToken(issuer, handler.ScopeUsagePrice))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

func TestUsagePrice_BadBodiesAre400(t *testing.T) {
	uc := &stubUsage{}
	issuer, h := usageServer(t, uc)
	tok := serviceToken(issuer, handler.ScopeUsagePrice)
	for name, body := range map[string]string{
		"not json":         `{`,
		"empty":            ``,
		"array":            `[]`,
		"trailing":         goodBody + goodBody,
		"fractional qty":   strings.Replace(goodBody, `1500`, `1.5`, 1),
		"string qty":       strings.Replace(goodBody, `1500`, `"1500"`, 1),
		"no date":          strings.Replace(goodBody, `"usageDate":"2026-12-30T12:00:00+01:00"`, `"x":1`, 1),
		"date not rfc3339": strings.Replace(goodBody, `2026-12-30T12:00:00+01:00`, `2026-12-30`, 1),
		"too large":        `{"usageType":"` + strings.Repeat("a", 5000) + `"}`,
	} {
		rec := post(h, tok, body)
		require.Equal(t, http.StatusBadRequest, rec.Code, name)
		assert.Contains(t, rec.Body.String(), `"code":"badRequest"`, name)
	}
	assert.Zero(t, uc.calls)
}

func TestUsagePrice_MapsTheUseCaseOutcomes(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		status int
		retry  bool
	}{
		"invalid":  {domain.ErrInvalidUsageQuery, http.StatusBadRequest, false},
		"no price": {domain.ErrNoUsagePrice, http.StatusNotFound, false},
		"customer": {domain.ErrCustomerNotReplicated, http.StatusServiceUnavailable, true},
		"fault":    {errors.New("db down"), http.StatusInternalServerError, false},
	} {
		issuer, h := usageServer(t, &stubUsage{err: tc.err})
		rec := post(h, serviceToken(issuer, handler.ScopeUsagePrice), goodBody)
		require.Equal(t, tc.status, rec.Code, name)
		assert.Equal(t, tc.retry, rec.Header().Get("Retry-After") != "", name)
		assert.NotContains(t, rec.Body.String(), "db down", "an internal error is not echoed")
	}
}

func TestUsagePrice_WithoutAuthIsAlways503(t *testing.T) {
	uc := &stubUsage{}
	mux := http.NewServeMux()
	handler.NewUsagePriceAPI(uc, nil).Register(mux)
	rec := post(mux, "", goodBody)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Contains(t, rec.Body.String(), "AUTH_ISSUER_URL")
	assert.Zero(t, uc.calls)
}

type brokenWriter struct{ header http.Header }

func (b *brokenWriter) Header() http.Header        { return b.header }
func (b *brokenWriter) Write([]byte) (int, error)  { return 0, errors.New("connection closed") }
func (b *brokenWriter) WriteHeader(statusCode int) {}

func TestUsagePrice_AFailedWriteIsLoggedNotFatal(t *testing.T) {
	issuer, h := usageServer(t, &stubUsage{})
	req := httptest.NewRequest(http.MethodPost, handler.UsagePricePath, strings.NewReader(goodBody))
	req.Header.Set("Authorization", "Bearer "+serviceToken(issuer, handler.ScopeUsagePrice))
	h.ServeHTTP(&brokenWriter{header: http.Header{}}, req)
}

// ---- the contract shared with Rating (docs/interfaces/pricing-usage-price.json) ----

type contractCase struct {
	Name  string `json:"name"`
	Given *struct {
		UnitAmount      string  `json:"unitAmount"`
		Currency        string  `json:"currency"`
		TaxCategory     string  `json:"taxCategory"`
		Tier            string  `json:"tier"`
		CampaignPercent float64 `json:"campaignPercent"`
	} `json:"given"`
	Request  json.RawMessage `json:"request"`
	Status   int             `json:"status"`
	Response json.RawMessage `json:"response"`
}

func loadContract(t *testing.T) (cases []contractCase, path string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "docs", "interfaces", "pricing-usage-price.json"))
	require.NoError(t, err)
	var doc struct {
		Path  string         `json:"path"`
		Cases []contractCase `json:"cases"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))
	require.NotEmpty(t, doc.Cases)
	return doc.Cases, doc.Path
}

// contractRepo is the replica of one case: just what the use case reads.
type contractRepo struct {
	ports.Repository
	given *contractCase
}

func (r contractRepo) GetUsagePrice(_ context.Context, _, usageType string) (domain.UsagePrice, bool, error) {
	if r.given.Given == nil {
		return domain.UsagePrice{}, false, nil
	}
	return domain.UsagePrice{UsageType: usageType, UnitAmount: r.given.Given.UnitAmount, Currency: r.given.Given.Currency, TaxCategory: r.given.Given.TaxCategory}, true, nil
}
func (r contractRepo) GetCustomerTier(context.Context, string) (string, bool, error) {
	return r.given.Given.Tier, true, nil
}
func (r contractRepo) GetCustomerCountry(context.Context, string) (string, error) { return "", nil }
func (r contractRepo) GetCampaigns(context.Context) ([]domain.Campaign, error) {
	if p := r.given.Given.CampaignPercent; p > 0 {
		return []domain.Campaign{{ID: "c", Name: "c", Percent: p}}, nil
	}
	return nil, nil
}

func TestUsagePrice_ReplaysTheContractSharedWithRating(t *testing.T) {
	cases, path := loadContract(t)
	assert.Equal(t, handler.UsagePricePath, path)
	tax := domain.TaxTable{Default: 0.24, Rates: map[string]float64{"reduced": 0.10, "zero": 0}}
	for _, c := range cases {
		c := c
		t.Run(c.Name, func(t *testing.T) {
			uc := usecase.NewUsagePriceUseCase(contractRepo{given: &c}, tax)
			issuer, h := usageServer(t, uc)

			rec := post(h, serviceToken(issuer, handler.ScopeUsagePrice), string(c.Request))

			require.Equal(t, c.Status, rec.Code, rec.Body.String())
			if c.Status != http.StatusOK {
				return
			}
			assert.Equal(t, exactJSON(t, c.Response), exactJSON(t, rec.Body.Bytes()), "the answer is the contract's, number text included")
		})
	}
}

// exactJSON is the object with every number kept as its text, so 12.50 and 12.5 differ.
func exactJSON(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v map[string]any
	require.NoError(t, dec.Decode(&v))
	return v
}
