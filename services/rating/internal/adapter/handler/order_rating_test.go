package handler_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/rating/internal/adapter/handler"
	"tmf/services/rating/internal/core/domain"
)

const orderRatingBody = `{"orderId":"7b1e7a52-3c53-4c0f-8d55-0e1f4c2f6a11","customerId":"cust-1","ignored":1,
	"items":[{"id":"i-1","itemPrice":[{"priceType":"recurring","unitPrice":10,"currency":"EUR"}]}],
	"taxRates":{"i-1":0.24}}`

func operatorRateToken() string { return token("ops-1", handler.ScopeOrderRate) }

func postOrderRating(h http.Handler, tok, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, handler.OrderRatingPath, strings.NewReader(body))
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestPostOrderRating_RatesTheOrderWithTheOperatorsRatesAndAttributesTheWrite(t *testing.T) {
	svc := newSvc()
	svc.ratedOut = []domain.Charge{svc.charge}

	rec := postOrderRating(serve(svc), operatorRateToken(), orderRatingBody)

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var got []map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.Len(t, got, 1)
	assert.Equal(t, "ch-1", got[0]["id"])
	require.Len(t, svc.ratedBy, 1)
	assert.Equal(t, "7b1e7a52-3c53-4c0f-8d55-0e1f4c2f6a11", svc.ratedBy[0].OrderID)
	assert.Equal(t, "cust-1", svc.ratedBy[0].CustomerID)
	assert.JSONEq(t, `[{"id":"i-1","itemPrice":[{"priceType":"recurring","unitPrice":10,"currency":"EUR"}]}]`, string(svc.ratedBy[0].Items))
	assert.Equal(t, map[string]json.Number{"i-1": "0.24"}, svc.ratesIn)
	assert.Equal(t, "ops-1", svc.ratedUser, "the audit user is the operator's subject")
}

func TestPostOrderRating_AnOrderRatedAlreadyIs200WithNoCharges(t *testing.T) {
	rec := postOrderRating(serve(newSvc()), operatorRateToken(), orderRatingBody)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `[]`, rec.Body.String())
}

func TestPostOrderRating_NeedsATokenAndTheScope(t *testing.T) {
	svc := newSvc()
	h := serve(svc)
	assert.Equal(t, http.StatusUnauthorized, postOrderRating(h, "", orderRatingBody).Code)
	for name, tok := range map[string]string{
		"read scope":     token("ops", handler.ScopeChargeReadAny),
		"usage scope":    usageToken(),
		"customer token": customerToken("cust-1", handler.ScopeChargeRead),
	} {
		rec := postOrderRating(h, tok, orderRatingBody)
		require.Equal(t, http.StatusForbidden, rec.Code, name)
		assert.Contains(t, rec.Header().Get("WWW-Authenticate"), handler.ScopeOrderRate, name)
	}
	assert.Empty(t, svc.ratedBy, "nothing is rated without the scope")
}

func TestPostOrderRating_RefusesABodyThatIsNotAnOrder(t *testing.T) {
	for name, body := range map[string]string{
		"not json":       `nope`,
		"rates not nums": `{"orderId":"x","taxRates":{"i":"abc"}}`,
	} {
		svc := newSvc()
		rec := postOrderRating(serve(svc), operatorRateToken(), body)
		assert.Equal(t, http.StatusBadRequest, rec.Code, name)
		assert.Empty(t, svc.ratedBy, name)
	}
}

func TestPostOrderRating_MapsTheFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		status int
		body   string
	}{
		"rates do not fit": {fmt.Errorf("%w: no item %q in the order", domain.ErrInvalidRating, "x"), http.StatusBadRequest, `no item \"x\"`},
		"still unratable":  {fmt.Errorf("%w: item bad", domain.ErrInvalidEvent), http.StatusUnprocessableEntity, "item bad"},
		"no account":       {domain.ErrNoAccount, http.StatusUnprocessableEntity, "noBillingAccount"},
		"anything else":    {errors.New("db down"), http.StatusInternalServerError, "internalError"},
	} {
		svc := newSvc()
		svc.ratedError = tc.err
		rec := postOrderRating(serve(svc), operatorRateToken(), orderRatingBody)
		require.Equal(t, tc.status, rec.Code, name)
		assert.Contains(t, rec.Body.String(), tc.body, name)
		assert.NotContains(t, rec.Body.String(), "db down", name)
	}
}
