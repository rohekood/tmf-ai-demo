package handler_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/rating/internal/adapter/handler"
	"tmf/services/rating/internal/core/domain"
	"tmf/services/rating/internal/core/ports"
)

const usageBody = `{"id":"7b1e7a52-3c53-4c0f-8d55-0e1f4c2f6a11","usageDate":"2026-12-30T12:00:00+01:00","usageType":"data","quantity":1500,
	"billingAccount":{"id":"cust-1"},"productOffering":{"id":"off-1"}}`

func usageToken() string { return token("mediation", handler.ScopeUsageWrite) }

func post(h http.Handler, tok, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, handler.UsagePath, strings.NewReader(body))
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func usageCharge() domain.Charge {
	return domain.Charge{
		ID: "ch-u", CustomerID: "cust-1", OfferingID: "off-1", Type: domain.TypeUsage, Quantity: 1500,
		Net: 1000, TaxRate: "0.2000", Tax: 200, Gross: 1200, Currency: "EUR", RatedAt: charged,
		UsageID: "u-1", UsageType: "data", UsageDate: time.Date(2026, 12, 30, 11, 0, 0, 0, time.UTC),
	}
}

func TestPostUsage_CreatesTheChargeAndAttributesTheWriteToTheSource(t *testing.T) {
	svc := newSvc()
	svc.usageRes = ports.UsageResult{Charge: usageCharge(), Created: true}

	rec := post(serve(svc), usageToken(), usageBody)

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, handler.ChargePath+"/ch-u", rec.Header().Get("Location"))
	assert.JSONEq(t, `{
		"id":"ch-u","href":"/tmf-api/customerBillManagement/v4/appliedCustomerBillingRate/ch-u",
		"type":"usage","date":"2026-12-25T10:00:00Z","isBilled":false,"description":"usage u-1",
		"taxExcludedAmount":{"unit":"EUR","value":10.00},"taxIncludedAmount":{"unit":"EUR","value":12.00},
		"appliedTax":[{"taxRate":0.2000,"taxAmount":{"unit":"EUR","value":2.00}}],
		"billingAccount":{"id":"cust-1","@referredType":"BillingAccount"},
		"characteristic":[{"name":"usageId","value":"u-1"},{"name":"usageType","value":"data"},
			{"name":"usageDate","value":"2026-12-30T11:00:00Z"},{"name":"offeringId","value":"off-1"},{"name":"quantity","value":"1500"}],
		"@type":"AppliedCustomerBillingRate"}`, rec.Body.String())
	require.Len(t, svc.usageIn, 1)
	got := svc.usageIn[0]
	assert.True(t, got.Date.Equal(time.Date(2026, 12, 30, 11, 0, 0, 0, time.UTC)), "the offset is honoured")
	got.Date = time.Time{}
	assert.Equal(t, domain.UsageRecord{
		ID: "7b1e7a52-3c53-4c0f-8d55-0e1f4c2f6a11", CustomerID: "cust-1", OfferingID: "off-1", Type: "data", Quantity: 1500,
	}, got)
	assert.Equal(t, "mediation", svc.usageUser, "the audit user is the token's subject")
}

func TestPostUsage_ARedeliveryIs200AndFreeUsageIs204(t *testing.T) {
	svc := newSvc()
	svc.usageRes = ports.UsageResult{Charge: usageCharge()}
	rec := post(serve(svc), usageToken(), usageBody)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"id":"ch-u"`)
	assert.Empty(t, rec.Header().Get("Location"))

	svc.usageRes = ports.UsageResult{Free: true}
	rec = post(serve(svc), usageToken(), usageBody)
	assert.Equal(t, http.StatusNoContent, rec.Code)
	assert.Empty(t, rec.Body.String())
}

func TestPostUsage_NeedsATokenAndTheWriteScope(t *testing.T) {
	svc := newSvc()
	assert.Equal(t, http.StatusUnauthorized, post(serve(svc), "", usageBody).Code)
	for name, tok := range map[string]string{
		"read scope":     operatorToken(),
		"customer":       customerToken("cust-1", handler.ScopeChargeRead, handler.ScopeUsageWrite+":other"),
		"no scope":       token("x"),
		"pricing scope":  token("x", "usage:price"),
		"read:any ditto": token("x", handler.ScopeChargeReadAny),
	} {
		// The scope is checked before the body is read.
		rec := post(serve(svc), tok, "not json")
		require.Equal(t, http.StatusForbidden, rec.Code, name)
		assert.Contains(t, rec.Header().Get("WWW-Authenticate"), "insufficient_scope", name)
	}
	assert.Empty(t, svc.usageIn)
}

func TestPostUsage_RefusesABodyThatIsNotARecord(t *testing.T) {
	svc := newSvc()
	for name, body := range map[string]string{
		"not json":      "nope",
		"unknown field": `{"id":"x","surprise":1}`,
		"too large":     `{"id":"` + strings.Repeat("a", 20<<10) + `"}`,
		"bad date":      strings.Replace(usageBody, "2026-12-30T12:00:00+01:00", "yesterday", 1),
	} {
		rec := post(serve(svc), usageToken(), body)
		assert.Equal(t, http.StatusBadRequest, rec.Code, name)
	}
	assert.Empty(t, svc.usageIn)
}

func TestPostUsage_MapsTheFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		status int
	}{
		"invalid record": {domain.ErrInvalidUsage, http.StatusBadRequest},
		"reused id":      {domain.ErrUsageConflict, http.StatusConflict},
		"erased":         {domain.ErrCustomerErased, http.StatusConflict},
		"no price":       {domain.ErrNoUsagePrice, http.StatusUnprocessableEntity},
		"pricing down":   {domain.ErrPriceUnavailable, http.StatusBadGateway},
		"no account":     {domain.ErrNoAccount, http.StatusUnprocessableEntity},
		"account down":   {domain.ErrAccountUnavailable, http.StatusBadGateway},
		"not configured": {domain.ErrUsageDisabled, http.StatusServiceUnavailable},
		"anything else":  {errors.New("db down"), http.StatusInternalServerError},
	} {
		svc := newSvc()
		svc.usageErr = tc.err
		rec := post(serve(svc), usageToken(), usageBody)
		require.Equal(t, tc.status, rec.Code, name)
		assert.NotContains(t, rec.Body.String(), "db down", name)
	}
}

func TestGetsStillWorkForAUsageCharge(t *testing.T) {
	svc := newSvc()
	svc.charge = usageCharge()
	rec := get(serve(svc), handler.ChargePath+"/ch-u")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"type":"usage"`)
	assert.NotContains(t, rec.Body.String(), "orderId")
}
